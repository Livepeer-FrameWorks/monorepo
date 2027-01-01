package federation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/identity"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ClipCreator creates clips on the local cluster. Implemented by FoghornGRPCServer.
type ClipCreator interface {
	CreateClip(ctx context.Context, req *sharedpb.CreateClipRequest) (*sharedpb.CreateClipResponse, error)
}

// ArtifactCommandHandler dispatches artifact lifecycle commands locally.
// Implemented by FoghornGRPCServer; used by ForwardArtifactCommand.
type ArtifactCommandHandler interface {
	DeleteClip(ctx context.Context, req *sharedpb.DeleteClipRequest) (*sharedpb.DeleteClipResponse, error)
	StopDVR(ctx context.Context, req *sharedpb.StopDVRRequest) (*sharedpb.StopDVRResponse, error)
	DeleteDVR(ctx context.Context, req *sharedpb.DeleteDVRRequest) (*sharedpb.DeleteDVRResponse, error)
	DeleteVodAsset(ctx context.Context, req *sharedpb.DeleteVodAssetRequest) (*sharedpb.DeleteVodAssetResponse, error)
}

// FederationS3Client abstracts S3 operations used by federation so tests
// can inject fakes without real AWS credentials.
type FederationS3Client interface {
	GeneratePresignedGET(key string, expiry time.Duration) (string, error)
	GeneratePresignedPUT(key string, expiry time.Duration) (string, error)
	BuildClipS3Key(tenantID, streamName, clipHash, format string) string
	BuildDVRS3Key(tenantID, internalName, dvrHash string) string
	BuildVodS3Key(tenantID, artifactHash, filename string) string
	Delete(ctx context.Context, key string) error
	DeletePrefix(ctx context.Context, prefix string) (int, error)
}

// FederationServer implements the FoghornFederation gRPC service.
// It handles cross-cluster stream queries, origin-pull notifications,
// artifact preparation, and inbound peer frames via PeerChannel.
type FederationServer struct {
	foghornfederationpb.UnimplementedFoghornFederationServer
	logger          logging.Logger
	lb              *balancer.LoadBalancer
	clusterID       string
	controlCellID   string
	cache           *RemoteEdgeCache
	db              *sql.DB
	s3Client        FederationS3Client
	clipCreator     ClipCreator
	artifactHandler ArtifactCommandHandler
	peerManager     PeerAddrResolver
	droppedAdMu     sync.Mutex
	droppedAdLog    map[string]time.Time
	fedClient       *FederationClient
	originPreparer  artifactPreparer
	placement       PlacementRPC
	peerIdentity    PeerIdentityConfig
	peerAuth        peerAuthState
	// allowFederationMutations is the central gate for the entire inbound cross-cluster RPC surface. Production
	// enables it only with FEDERATION_ENABLED, where the shared service token is restricted to provider-operated
	// Foghorns. Self-hosted Helmsmans do not receive that credential or participate in federation. PeerChannel and
	// every unary RPC bind the caller cluster they claim to the caller's certificate identity (peer_identity.go,
	// unary_peer_identity.go); tenant authorization is not caller-bound, so third-party Foghorns still require the
	// service-identity-and-cluster-binding RFC before joining this boundary.
	//
	//   GATED (all inbound RPCs): QueryStream, PrepareArtifact, NotifyOriginPull, PeerChannel, MintStorageURLs,
	//   CreateRemoteClip, CreateRemoteDVR, DeleteStorageObjects, ForwardArtifactCommand, MigrateArtifactMetadata,
	//   ListTenantArtifacts, QueryPlacementCandidates, PreparePlacement.
	//
	// The zero value remains fail-closed for disabled deployments and focused server construction in tests.
	allowFederationMutations bool

	// Storage-cluster ownership inputs. Both PrepareArtifact (read-side
	// redirect) and MintStorageURLs (write-side ownership check) consult
	// these. Wired from cmd/foghorn/main.go; unset in tests by default
	// (canLocallyMintFor returns false for any non-empty target, which is
	// the conservative answer when we don't know).
	localS3Backing    S3Backing
	advertisedBacking AdvertisedBackingFunc
	isServedCluster   func(clusterID string) bool

	// storageMintCounter records MintStorageURLs outcomes. Optional;
	// nil-safe (the handler only increments when the counter is set).
	storageMintCounter *prometheus.CounterVec
}

func (s *FederationServer) recordStorageMint(result string) {
	if s.storageMintCounter == nil {
		return
	}
	s.storageMintCounter.WithLabelValues(result).Inc()
}

// AdvertisedBackingFunc returns the S3 backing tuple Quartermaster has on
// record for a cluster and what is known about it. Production answers from
// the cell's placement membership, and reads the tenant's cluster_peers only
// while no membership carrying backings was ever received.
type AdvertisedBackingFunc func(ctx context.Context, tenantID, clusterID string) (S3Backing, BackingState)

// BackingState says what is known about a cluster's S3 backing. Mirrors
// storage.BackingState.
type BackingState int

const (
	// BackingUnknown means the cluster's backing cannot be determined; this
	// pool never mints for it.
	BackingUnknown BackingState = iota
	// BackingNone means the cluster has no dedicated bucket, so a pool serving
	// it uses its own configured S3.
	BackingNone
	// BackingDedicated means the returned S3Backing is the cluster's keyspace.
	BackingDedicated
)

// S3Backing is the federation server's view of an S3 backing tuple.
// Equality on the full tuple is required for "this Foghorn pool can mint
// locally for that cluster" — bucket-name match alone collides across
// S3-compatible providers (MinIO, R2, Bunny Storage). Mirrors
// storage.S3Backing without the import dependency to keep package layering
// clean.
type S3Backing struct {
	Bucket   string
	Endpoint string
	Region   string
	Prefix   string // S3 keyspace prefix — part of the identity; compared EXACTLY (a different prefix is a different keyspace)
}

// Equal uses the canonical descriptor semantics shared with storage.S3Backing and control.BackendFingerprint:
// bucket/endpoint/prefix compared BYTE-FOR-BYTE, region's only transformation being empty→us-east-1. Case-folding or
// trimming here would disagree with the immutable-backend identity and let a remote be treated as locally mintable.
func (b S3Backing) Equal(other S3Backing) bool {
	region := func(r string) string {
		if r == "" {
			return "us-east-1"
		}
		return r
	}
	return b.Bucket == other.Bucket &&
		b.Endpoint == other.Endpoint &&
		region(b.Region) == region(other.Region) &&
		b.Prefix == other.Prefix
}

// PeerAddrResolver resolves gRPC addresses for peer clusters.
type PeerAddrResolver interface {
	GetPeerAddr(clusterID string) string
}

// PeerTenantAuthority is the optional half of peer identity: whether a peer is
// known not to carry a tenant. It exists as a separate interface so a resolver
// without it simply does not participate, and so the answer stays one-sided —
// only positive exclusion is actionable, absence of knowledge never is.
type PeerTenantAuthority interface {
	PeerExcludesTenant(clusterID, tenantID string) bool
}

// PeerCellAuthority is the other half: which control cell a peer cluster belongs
// to, per Quartermaster/Commodore peer records rather than per the peer's own
// claim. A stream advertisement names the cell its records are filed under, so
// without this the key is whatever the sender puts on the wire.
type PeerCellAuthority interface {
	PeerControlCell(clusterID string) (string, bool)
}

// PeerKnownAuthority reports whether Quartermaster or a stream membership names
// a cluster as this cell's peer. A frame that changes what this cell does
// (refusing a publisher, blocking a pull) is applied only from a known peer:
// the shared service token proves nothing about which cell is calling, and a
// cluster no record names has no business affecting this one.
type PeerKnownAuthority interface {
	PeerKnown(clusterID string) bool
}

// FederationServerConfig holds dependencies for the federation server.
type FederationServerConfig struct {
	Logger          logging.Logger
	LB              *balancer.LoadBalancer
	ClusterID       string
	ControlCellID   string
	Cache           *RemoteEdgeCache
	DB              *sql.DB
	S3Client        FederationS3Client
	ClipCreator     ClipCreator
	ArtifactHandler ArtifactCommandHandler
	PeerManager     PeerAddrResolver
	FedClient       *FederationClient
	Placement       PlacementRPC
	// PeerIdentity authenticates PeerChannel callers and unary cluster claims.
	PeerIdentity PeerIdentityConfig

	// Storage ownership inputs (optional; when unset, canLocallyMintFor
	// returns false and PrepareArtifact emits redirect for any non-empty
	// authoritative cluster). Production wires all three from
	// cmd/foghorn/main.go; tests can omit them or set focused stubs.
	LocalS3Backing    S3Backing
	AdvertisedBacking AdvertisedBackingFunc
	IsServedCluster   func(clusterID string) bool
	// AllowFederationMutations enables the entire inbound federation RPC surface for provider-controlled
	// Foghorns. The entrypoint sets it with FEDERATION_ENABLED; its zero value remains fail-closed.
	AllowFederationMutations bool
	// StorageMintCounter records MintStorageURLs outcomes (label: result). Optional.
	StorageMintCounter *prometheus.CounterVec
}

// Validate reports the first dependency a server serving the federation surface
// is missing. A server built for focused tests or for local origin-pull
// arrangement may omit any of them; one that accepts peer RPCs may not, because
// each missing dependency turns a peer-authority check or a peer call into a
// refusal for every request.
func (cfg FederationServerConfig) Validate() error {
	if !cfg.AllowFederationMutations {
		return nil
	}
	required := []struct {
		name  string
		value any
	}{
		{"Logger", cfg.Logger},
		{"LB", cfg.LB},
		{"Cache", cfg.Cache},
		{"DB", cfg.DB},
		{"PeerManager", cfg.PeerManager},
		{"FedClient", cfg.FedClient},
		{"Placement", cfg.Placement},
		{"ClipCreator", cfg.ClipCreator},
		{"ArtifactHandler", cfg.ArtifactHandler},
		{"AdvertisedBacking", cfg.AdvertisedBacking},
		{"IsServedCluster", cfg.IsServedCluster},
	}
	for _, dep := range required {
		if isNilDependency(dep.value) {
			return fmt.Errorf("federation server requires %s", dep.name)
		}
	}
	if strings.TrimSpace(cfg.ClusterID) == "" {
		return errors.New("federation server requires ClusterID")
	}
	if _, ok := cfg.PeerManager.(PeerTenantAuthority); !ok {
		return errors.New("federation server PeerManager must answer peer tenant scope")
	}
	if _, ok := cfg.PeerManager.(PeerCellAuthority); !ok {
		return errors.New("federation server PeerManager must answer peer control cells")
	}
	if _, ok := cfg.PeerManager.(PeerKnownAuthority); !ok {
		return errors.New("federation server PeerManager must answer which peers are known")
	}
	if strings.TrimSpace(cfg.PeerIdentity.CAFile) != "" && isNilDependency(cfg.PeerIdentity.Nodes) {
		return errors.New("federation server requires PeerIdentity.Nodes to bind authenticated peers")
	}
	return nil
}

// isNilDependency also catches a nil pointer, map or func held in a non-nil
// interface, which a plain == nil comparison reads as present.
func isNilDependency(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}

// artifactPreparer asks a peer cell's PrepareArtifact.
type artifactPreparer interface {
	PrepareArtifact(ctx context.Context, clusterID, addr string, req *foghornfederationpb.PrepareArtifactRequest) (*foghornfederationpb.PrepareArtifactResponse, error)
}

// NewFederationServer creates a new federation gRPC server.
func NewFederationServer(cfg FederationServerConfig) *FederationServer {
	var originPreparer artifactPreparer
	if cfg.FedClient != nil {
		originPreparer = cfg.FedClient
	}
	return &FederationServer{
		originPreparer:    originPreparer,
		logger:            cfg.Logger,
		lb:                cfg.LB,
		clusterID:         cfg.ClusterID,
		controlCellID:     cfg.ControlCellID,
		cache:             cfg.Cache,
		db:                cfg.DB,
		s3Client:          cfg.S3Client,
		clipCreator:       cfg.ClipCreator,
		artifactHandler:   cfg.ArtifactHandler,
		peerManager:       cfg.PeerManager,
		fedClient:         cfg.FedClient,
		placement:         cfg.Placement,
		peerIdentity:      cfg.PeerIdentity,
		localS3Backing:    cfg.LocalS3Backing,
		advertisedBacking: cfg.AdvertisedBacking,
		isServedCluster:   cfg.IsServedCluster,

		allowFederationMutations: cfg.AllowFederationMutations,
		storageMintCounter:       cfg.StorageMintCounter,
	}
}

// federationMutationsDisabled reports whether the cross-cluster surface is fail-closed. Every inbound RPC calls
// this after service auth so FEDERATION_ENABLED disables and enables the surface as one unit.
func (s *FederationServer) federationMutationsDisabled() bool {
	return !s.allowFederationMutations
}

// canLocallyMintFor reports whether this Foghorn pool can mint presigned
// URLs against the named storage cluster's S3 for the given tenant.
// A served cluster without dedicated backing uses the pool's configured S3,
// as ResolveOriginDurable does for freeze writes. An advertised backing must
// match the local client's full tuple. An unknown backing and unconfigured
// authority fail closed.
//
// Unified ownership rule used by both PrepareArtifact (redirect emit when
// remote owns) and MintStorageURLs (callee validation that we actually own
// what the caller claims). Keeping the rule shared prevents asymmetry where
// a pool would redirect a read but accept a write to the same cluster.
func (s *FederationServer) canLocallyMintFor(ctx context.Context, tenantID, targetClusterID string) bool {
	tenant := strings.TrimSpace(tenantID)
	target := strings.TrimSpace(targetClusterID)
	if tenant == "" || target == "" {
		return false
	}
	if s.isServedCluster == nil || !s.isServedCluster(target) {
		return false
	}
	if s.advertisedBacking == nil || s.s3Client == nil {
		return false
	}
	advertised, state := s.advertisedBacking(ctx, tenant, target)
	switch {
	case state == BackingUnknown:
		return false
	case state == BackingNone || strings.TrimSpace(advertised.Bucket) == "":
		return true
	default:
		return s.localS3Backing.Equal(advertised)
	}
}

// RegisterServices registers the FoghornFederation service on the gRPC server.
func (s *FederationServer) RegisterServices(srv *grpc.Server) {
	foghornfederationpb.RegisterFoghornFederationServer(srv, s)
}

// QueryStream handles a peer cluster asking whether we have a stream and
// returns scored local edge candidates. Reuses the existing load balancer
// scoring algorithm and enriches results with DTSC URLs for origin-pull.
func (s *FederationServer) QueryStream(ctx context.Context, req *foghornfederationpb.QueryStreamRequest) (*foghornfederationpb.QueryStreamResponse, error) {
	if err := s.authorizeFederationUnary(ctx, "QueryStream", req); err != nil {
		return nil, err
	}
	// Keep the entire surface fail-closed when federation is disabled, including read-side routing data.
	if s.federationMutationsDisabled() {
		return nil, status.Error(codes.FailedPrecondition, "federation_mutations_disabled")
	}
	if req.StreamName == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_name required")
	}
	if req.RequestingCluster == "" {
		return nil, status.Error(codes.InvalidArgument, "requesting_cluster required")
	}
	if req.TenantId == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if req.RequestingCluster == s.clusterID {
		return nil, status.Error(codes.InvalidArgument, "cannot query own cluster")
	}

	// Shared-LB tenant isolation: only return candidates if the stream belongs to the requested tenant
	sm := state.DefaultManager()
	if sm != nil {
		ss := sm.GetStreamState(req.StreamName)
		if ss != nil && ss.TenantID != "" && ss.TenantID != req.TenantId {
			return &foghornfederationpb.QueryStreamResponse{OriginClusterId: s.clusterID}, nil
		}
	}

	log := s.logger.WithFields(logging.Fields{
		"stream":             req.StreamName,
		"requesting_cluster": req.RequestingCluster,
		"viewer_lat":         req.ViewerLat,
		"viewer_lon":         req.ViewerLon,
	})

	// Score local nodes for this stream using the existing load balancer.
	// isSourceSelection=true restricts to nodes with active inputs (origin nodes only).
	lbctx := context.WithValue(ctx, ctxkeys.KeyClusterScope, req.TenantId)
	nodes, err := s.lb.GetTopNodesWithScores(lbctx, req.StreamName, req.ViewerLat, req.ViewerLon, nil, "", 10, req.IsSourceSelection)
	if err != nil {
		log.WithError(err).Debug("No local candidates for federated query")
		return &foghornfederationpb.QueryStreamResponse{OriginClusterId: s.clusterID}, nil
	}

	candidates := make([]*foghornfederationpb.EdgeCandidate, 0, len(nodes))
	sm = state.DefaultManager()
	instances := sm.GetStreamInstances(req.StreamName)
	sourceStreamName := req.StreamName
	var sourceEntry control.StreamEntry
	if control.StreamRegistryInstance != nil {
		if entry, resolveErr := control.StreamRegistryInstance.ResolveSourceByInternalName(ctx, req.StreamName); resolveErr == nil {
			sourceEntry = entry
		}
	}
	if sourceEntry.IngestMode != 0 {
		sourceStreamName = control.RuntimeNameFor(sourceEntry.IngestMode, sourceEntry.InternalName)
	} else if ss := sm.GetStreamState(req.StreamName); ss != nil && strings.Contains(ss.StreamName, "+") {
		sourceStreamName = control.MistSourceNameFromObservedStream(ss.StreamName)
	}

	for _, n := range nodes {
		ns := sm.GetNodeState(n.NodeID)
		if ns == nil {
			continue
		}

		instance := instances[n.NodeID]
		var sourceGeneration string
		var sourceRevision int64
		if instance.TenantID == req.TenantId && instance.Status == "live" && !instance.Replicated && (instance.Inputs > 0 || instance.Playable) {
			sourceGeneration, sourceRevision = confirmedPublisherBinding(sourceEntry, n.NodeID, req.TenantId, s.clusterID)
		}
		var leaseEpoch int64
		var publisherRuntime string
		if sourceGeneration != "" {
			leaseEpoch = confirmedPublisherEpoch(sourceEntry, n.NodeID, req.TenantId, s.clusterID)
			publisherRuntime = confirmedPublisherRuntimeName(sourceEntry, n.NodeID, req.TenantId, s.clusterID)
			if publisherRuntime != "" && instance.RuntimeName != publisherRuntime {
				continue
			}
		}
		nodeSourceName := sourceStreamName
		if sourceEntry.IngestMode != 0 {
			nodeSourceName = control.RuntimeNameForEntryNode(sourceEntry, s.controlCellID, n.NodeID)
		}
		dtscURL := control.BuildDTSCURI(n.NodeID, nodeSourceName, s.logger)

		var bufferState string
		var playable bool
		if instance.TenantID == req.TenantId {
			bufferState = instance.BufferState
			playable = instance.Playable
		}

		var viewerCount uint32
		viewers := sm.GetNodeActiveViewers(n.NodeID)
		if viewers > 0 {
			viewerCount = uint32(viewers)
		}

		isOrigin := instance.TenantID == req.TenantId && instance.Status == "live" && instance.Inputs > 0 && !instance.Replicated

		candidate := &foghornfederationpb.EdgeCandidate{
			NodeId:            n.NodeID,
			BaseUrl:           ns.BaseURL,
			DtscUrl:           dtscURL,
			BwScore:           n.Score,
			GeoScore:          0, // geo is baked into the composite score
			IsOrigin:          isOrigin,
			BufferState:       bufferState,
			Playable:          playable,
			GeoLat:            n.GeoLatitude,
			GeoLon:            n.GeoLongitude,
			ViewerCount:       viewerCount,
			CpuPercent:        ns.CPU,
			BwAvailable:       ns.EgressLink().RawAvailable(),
			RamUsed:           uint64(ns.RAMCurrent),
			RamMax:            uint64(ns.RAMMax),
			SourceGeneration:  sourceGeneration,
			SourceLeaseEpoch:  leaseEpoch,
			SourceRuntimeName: publisherRuntime,
			SourceRevision:    sourceRevision,
			ClusterId:         ns.ClusterID,
		}
		candidates = append(candidates, candidate)
	}

	log.WithField("candidates", len(candidates)).Info("Federated QueryStream responded")
	return &foghornfederationpb.QueryStreamResponse{
		Candidates:      candidates,
		OriginClusterId: s.clusterID,
	}, nil
}

// NotifyOriginPull handles a peer telling us they intend to pull a stream.
// We validate the stream exists locally, select the best source node,
// build a DTSC URL, and store an active replication record.
func (s *FederationServer) NotifyOriginPull(ctx context.Context, req *foghornfederationpb.OriginPullNotification) (*foghornfederationpb.OriginPullAck, error) {
	if err := s.authorizeFederationUnary(ctx, "NotifyOriginPull", req); err != nil {
		return nil, err
	}
	// Origin-pull routing changes are governed by the same all-or-nothing federation gate.
	if s.federationMutationsDisabled() {
		return &foghornfederationpb.OriginPullAck{Accepted: false, Reason: "federation_mutations_disabled"}, nil
	}
	return s.prepareOriginPull(ctx, req)
}

func (s *FederationServer) sourceControlCellID() string {
	if s.controlCellID != "" {
		return s.controlCellID
	}
	return s.clusterID
}

// Signed placement names this cell by its control-cell identity. The legacy
// /source path instead names the origin media cluster it got from Commodore,
// which for this Foghorn is its CLUSTER_ID. Both are accepted because both are
// configured aliases of this same cell.
func (s *FederationServer) matchesSourceCell(cellID string) bool {
	return cellID != "" && (cellID == s.sourceControlCellID() || cellID == s.clusterID)
}

// prepareLocalOriginPull is an in-process path, not a federation RPC. Both
// nodes must belong to this cell; remote callers still enter NotifyOriginPull.
func (s *FederationServer) prepareLocalOriginPull(ctx context.Context, req *foghornfederationpb.OriginPullNotification) (*foghornfederationpb.OriginPullAck, error) {
	if err := s.validateLocalPullDestination(req.GetSourceCellId(), req.GetSourceClusterId(), req.GetSourceNodeId(), req.GetDestClusterId(), req.GetDestNodeId()); err != nil {
		return nil, err
	}
	return s.prepareOriginPull(ctx, req)
}

func (s *FederationServer) validateLocalPullDestination(sourceCell, sourceCluster, sourceNode, destCluster, destNode string) error {
	if s == nil || s.isServedCluster == nil || !s.matchesSourceCell(sourceCell) ||
		!s.isServedCluster(sourceCluster) || !s.isServedCluster(destCluster) || sourceNode == destNode {
		return status.Error(codes.PermissionDenied, "local source preparation requires local source and destination")
	}
	node := state.DefaultManager().GetNodeState(destNode)
	if node == nil || !node.IsHealthy || node.IsStale || !node.ProbeVerified || node.OperationalMode == state.NodeModeMaintenance ||
		node.ClusterID != destCluster || !freshPlacementEvidence(node.LastHeartbeat, time.Now()) {
		return status.Error(codes.FailedPrecondition, "local pull destination is not registered")
	}
	return nil
}

func (s *FederationServer) prepareOriginPull(ctx context.Context, req *foghornfederationpb.OriginPullNotification) (*foghornfederationpb.OriginPullAck, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if !validOriginPullNotification(req) {
		return nil, status.Error(codes.InvalidArgument, "invalid origin-pull binding")
	}
	if req.GetSourceCellId() != "" && !s.matchesSourceCell(req.GetSourceCellId()) {
		return &foghornfederationpb.OriginPullAck{Accepted: false, Reason: "source control cell mismatch"}, nil
	}
	if req.StreamName == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_name required")
	}
	if req.TenantId == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if req.DestClusterId == "" {
		return nil, status.Error(codes.InvalidArgument, "dest_cluster_id required")
	}

	log := s.logger.WithFields(logging.Fields{
		"stream":       req.StreamName,
		"dest_cluster": req.DestClusterId,
		"dest_node":    req.DestNodeId,
	})
	if s.cache == nil {
		return &foghornfederationpb.OriginPullAck{Accepted: false, Reason: "origin-pull cache unavailable"}, nil
	}

	// Find best source node for the stream
	sourceNodeID := req.SourceNodeId
	if sourceNodeID == "" {
		lbCtx := context.WithValue(ctx, ctxkeys.KeyClusterScope, req.TenantId)
		// Auto-select: use load balancer to find best node with this stream
		// isSourceSelection=true to find nodes with active inputs (not replicated)
		bestHost, _, _, _, _, err := s.lb.GetBestNodeWithScore(lbCtx, req.StreamName, 0, 0, nil, "", true)
		if err != nil {
			warnUnlessCallerCancelled(ctx, log.WithError(err), err, "No source node available for origin-pull")
			return &foghornfederationpb.OriginPullAck{
				Accepted: false,
				Reason:   "no source node available: " + err.Error(),
			}, nil
		}
		sourceNodeID = s.lb.GetNodeIDByHost(bestHost)
		if sourceNodeID == "" {
			return &foghornfederationpb.OriginPullAck{
				Accepted: false,
				Reason:   "could not resolve source node ID",
			}, nil
		}
	}

	// Verify stream exists locally. Live/pull/native rely on Mist state
	// because their hotness IS Mist state. dvr+<token> is different:
	// dvr+ is only Mist-active when a local viewer has it open, but the
	// DVR can be playable (segments being written, playlist up to date)
	// without Mist state. Source-side check for dvr+ consults the DVR
	// recording row instead — Mist on the recording node bootstraps
	// dvr+ on demand when the DTSC pull arrives.
	sm := state.DefaultManager()
	sourceMediaClusterID := ""
	if node := sm.GetNodeState(sourceNodeID); node != nil && s.clusterID != "" && validPullIdentity(node.ClusterID) {
		sourceMediaClusterID = node.ClusterID
	}
	if req.GetSourceClusterId() != "" && req.GetSourceClusterId() != sourceMediaClusterID {
		return &foghornfederationpb.OriginPullAck{Accepted: false, Reason: "source virtual cluster mismatch"}, nil
	}
	sourceStreamName := req.StreamName
	configuredOrigin := false
	if strings.HasPrefix(req.StreamName, "dvr+") {
		if !control.DVRRecordingSource(ctx, s.db, req.TenantId, strings.TrimPrefix(req.StreamName, "dvr+"), sourceNodeID) {
			return &foghornfederationpb.OriginPullAck{
				Accepted: false,
				Reason:   "dvr not recording locally",
			}, nil
		}
		// For dvr+ the runtime name IS the source name; Mist's dvr+
		// wildcard activates the stream on the incoming DTSC pull.
	} else {
		ss := sm.GetStreamState(req.StreamName)
		if ss == nil {
			return &foghornfederationpb.OriginPullAck{
				Accepted: false,
				Reason:   "stream not found locally",
			}, nil
		}
		if ss.TenantID != req.TenantId {
			return &foghornfederationpb.OriginPullAck{
				Accepted: false,
				Reason:   "stream tenant mismatch",
			}, nil
		}
		instance, exists := sm.GetStreamInstances(req.StreamName)[sourceNodeID]
		if !exists || instance.TenantID != req.TenantId || instance.Status != "live" || (instance.Inputs == 0 && !instance.Playable) {
			return &foghornfederationpb.OriginPullAck{Accepted: false, Reason: OriginPullSourceNotServingReason}, nil
		}
		// A relayed copy is never a relay source, whatever the notification
		// carries. Conditioning this on a source generation would let a caller
		// omit that field — which a configured pull legitimately does, since it
		// has no publisher generation — and be handed a DTSC URL for a replica.
		if instance.Replicated {
			return &foghornfederationpb.OriginPullAck{Accepted: false, Reason: "source node is a relay"}, nil
		}
		if control.StreamRegistryInstance != nil {
			if entry, err := control.StreamRegistryInstance.ResolveSourceByInternalName(ctx, req.StreamName); err == nil && entry.IngestMode != 0 {
				sourceStreamName = control.RuntimeNameForEntryNode(entry, s.controlCellID, sourceNodeID)
				configuredOrigin = entry.IngestMode == control.IngestPull || entry.IngestMode == control.IngestMistNative
			} else if strings.Contains(ss.StreamName, "+") {
				sourceStreamName = control.MistSourceNameFromObservedStream(ss.StreamName)
			}
		} else if strings.Contains(ss.StreamName, "+") {
			sourceStreamName = control.MistSourceNameFromObservedStream(ss.StreamName)
		}
	}
	// The requester names the publisher's own runtime, which the request check
	// derives from the publisher's generation and the lease check below proves
	// current. This replica's registry may not have that name yet.
	if req.GetSourceRuntimeName() != "" {
		sourceStreamName = req.GetSourceRuntimeName()
	}
	dtscURL := control.BuildDTSCURI(sourceNodeID, sourceStreamName, s.logger)
	if dtscURL == "" {
		return &foghornfederationpb.OriginPullAck{
			Accepted: false,
			Reason:   "could not build DTSC URI for source node",
		}, nil
	}

	// Record source-side outbound pull on the unified registry. If the
	// registry isn't installed we can't durably track the handoff, so
	// refuse the request rather than silently ack a pull we can't
	// observe.
	if control.StreamRegistryInstance == nil {
		log.Error("Cannot track outbound pull: stream registry unavailable")
		return &foghornfederationpb.OriginPullAck{
			Accepted: false,
			Reason:   "origin-pull temporarily unavailable",
		}, nil
	}
	if req.GetSourceLeaseEpoch() > 0 {
		if err := control.StreamRegistryInstance.VerifyPublisherSourceLease(ctx, req.TenantId, req.StreamName, sourceNodeID, req.GetSourceGeneration(), req.GetSourceLeaseEpoch()); err != nil {
			return &foghornfederationpb.OriginPullAck{Accepted: false, Reason: "publisher ownership could not be verified"}, nil
		}
	}
	outbound := control.OutboundPull{
		TenantID:             req.TenantId,
		SourceMediaClusterID: sourceMediaClusterID,
		SourceGeneration:     req.GetSourceGeneration(), SourceRevision: req.GetSourceRevision(), AttemptID: req.GetAttemptId(),
		SourceLeaseEpoch: req.GetSourceLeaseEpoch(), SourceRuntimeName: req.GetSourceRuntimeName(), DestRuntimeName: req.GetDestRuntimeName(),
		DestClusterID: req.DestClusterId,
		DestNodeID:    req.DestNodeId,
		SourceNodeID:  sourceNodeID,
		DTSCURL:       dtscURL,
	}
	var recorded control.OutboundPull
	var err error
	if configuredOrigin {
		recorded, err = control.StreamRegistryInstance.RecordOutboundConfiguredPull(ctx, req.StreamName, outbound)
	} else {
		recorded, err = control.StreamRegistryInstance.RecordOutboundPull(ctx, req.StreamName, outbound)
	}
	if err != nil {
		warnUnlessCallerCancelled(ctx, log.WithError(err), err, "Cannot persist outbound pull")
		return &foghornfederationpb.OriginPullAck{Accepted: false, Reason: "origin-pull temporarily unavailable"}, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, status.FromContextError(ctxErr).Err()
	}

	reservationID := "origin-out:" + recorded.AttemptID + ":" + req.StreamName + ":" + req.DestClusterId + ":" + req.DestNodeId
	allowed, reserveErr := state.DefaultManager().HoldNodeBandwidth(ctx, reservationID, sourceNodeID, req.StreamName, state.BandwidthEgress, state.DefaultManager().EstimateStreamBandwidth(sourceNodeID, req.StreamName))
	if reserveErr != nil {
		return nil, reserveErr
	}
	if !allowed {
		return &foghornfederationpb.OriginPullAck{Accepted: false, Reason: "source egress capacity exhausted"}, nil
	}
	log.WithFields(logging.Fields{
		"source_node": sourceNodeID,
		"dtsc_url":    dtscURL,
	}).Info("Origin-pull accepted")

	ack := &foghornfederationpb.OriginPullAck{
		Accepted:         true,
		DtscUrl:          dtscURL,
		SourceGeneration: recorded.SourceGeneration, SourceRevision: recorded.SourceRevision, AttemptId: recorded.AttemptID,
		SourceLeaseEpoch: recorded.SourceLeaseEpoch, SourceRuntimeName: recorded.SourceRuntimeName, DestRuntimeName: recorded.DestRuntimeName,
		SourceNodeId: recorded.SourceNodeID, TenantId: recorded.TenantID, DestClusterId: recorded.DestClusterID, DestNodeId: recorded.DestNodeID,
	}
	ack.DtscUrl, err = control.SourcePullURL(dtscURL, req.StreamName, recorded)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "source pull credential is unavailable")
	}
	if req.GetSourceClusterId() != "" {
		ack.SourceCellId, ack.SourceClusterId = req.GetSourceCellId(), recorded.SourceMediaClusterID
	}
	return ack, nil
}

// federatedPresignTTL is the lifetime of the storage GET URLs PrepareArtifact
// hands another cell. The URLs carry it in their signature; the requesting
// cell reads it there to bound how long its relays reuse them.
const federatedPresignTTL = 15 * time.Minute

// one of: (a) a presigned S3 GET URL when sync_status='synced'; (b) a
// node-specific peer_relay_url + opaque peer_relay_grant_id when an
// origin node holds the canonical full file but S3 sync is pending —
// the requesting cluster forwards the grant id opaquely and only the
// origin cluster's Foghorn validates it (online, via AuthorizeRelayPull);
// (c) Ready=false when neither applies, so the requesting cluster
// surfaces 503 (no polling).
// S3 credentials never leave the origin cluster in either case.
func (s *FederationServer) PrepareArtifact(ctx context.Context, req *foghornfederationpb.PrepareArtifactRequest) (resp *foghornfederationpb.PrepareArtifactResponse, err error) {
	if err = s.authorizeFederationUnary(ctx, "PrepareArtifact", req); err != nil {
		return nil, err
	}
	// Keep presigned URLs and relay capabilities behind the same federation gate as mutation RPCs.
	if s.federationMutationsDisabled() {
		return nil, status.Error(codes.FailedPrecondition, "federation_mutations_disabled")
	}
	hash := req.GetArtifactId()
	if hash == "" {
		hash = req.GetClipHash()
	}
	if hash == "" {
		return nil, status.Error(codes.InvalidArgument, "artifact_id or clip_hash required")
	}
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if s.db == nil {
		return &foghornfederationpb.PrepareArtifactResponse{Error: "origin storage not configured"}, nil
	}
	// s.s3Client is checked at the call sites that need to mint
	// presigned URLs — the peer-relay fallback path doesn't need it.

	log := s.logger.WithFields(logging.Fields{
		"artifact_hash":      hash,
		"tenant_id":          tenantID,
		"requesting_cluster": req.GetRequestingCluster(),
		"artifact_type":      req.GetArtifactType(),
	})
	// The requesting cell only sees the refusal text or status; this is the
	// one record of why a cross-cell playback could not be prepared here.
	defer func() {
		switch {
		case err != nil:
			warnUnlessCallerCancelled(ctx, log.WithError(err), err, "PrepareArtifact failed")
		case resp != nil && resp.GetError() != "":
			log.WithField("refusal", resp.GetError()).Info("PrepareArtifact refused")
		case resp != nil:
			log.WithFields(logging.Fields{
				"ready": resp.GetReady(), "redirect_cluster_id": resp.GetRedirectClusterId(),
				"presigned": resp.GetUrl() != "", "peer_relay": resp.GetPeerRelayUrl() != "",
			}).Info("PrepareArtifact served")
		}
	}()

	descriptor, err := foghorndb.New(s.db).GetFederatedArtifactDescriptor(ctx, foghorndb.GetFederatedArtifactDescriptorParams{ArtifactHash: hash, TenantID: tenantID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &foghornfederationpb.PrepareArtifactResponse{Error: control.PrepareArtifactNotFoundRefusal}, nil
		}
		if callerCancelled(ctx, err) {
			log.WithError(err).Debug("PrepareArtifact DB query cancelled by the caller")
		} else {
			log.WithError(err).Error("PrepareArtifact DB query failed")
		}
		return nil, status.Error(codes.Internal, "failed to query artifact")
	}
	internalName, streamInternalName, artifactType := descriptor.InternalName, descriptor.StreamInternalName, descriptor.ArtifactType
	format, storageLocation, syncStatus := descriptor.Format, descriptor.StorageLocation, descriptor.SyncStatus
	sizeBytes, authoritativeCluster, recordedObjectKey := descriptor.SizeBytes, descriptor.AuthoritativeCluster, descriptor.ObjectKey
	if artifactType == "dvr" {
		if req.GetArtifactType() != "dvr" {
			return &foghornfederationpb.PrepareArtifactResponse{Error: "artifact type mismatch"}, nil
		}
		recording, err := foghorndb.New(s.db).DVRRecordingState(ctx, foghorndb.DVRRecordingStateParams{
			TenantID: tenantID, ArtifactHash: hash,
		})
		if err != nil {
			return nil, status.Error(codes.Unavailable, "recording state unavailable")
		}
		recordingStatus, recordingNode := recording.Status, recording.NodeID
		active := control.IsActiveDVRStatus(recordingStatus)
		latestChapter := ""
		if !active {
			recordingNode = ""
			// A stopped recording plays its latest finalized chapter; the
			// chapters are only in this cell's catalog.
			chapter, chapterErr := foghorndb.New(s.db).LatestPlayableDVRChapterID(ctx, hash)
			if chapterErr != nil && !errors.Is(chapterErr, sql.ErrNoRows) {
				return nil, status.Error(codes.Unavailable, "recording chapters unavailable")
			}
			if chapter.Valid {
				latestChapter = chapter.String
			}
		}
		return &foghornfederationpb.PrepareArtifactResponse{
			Ready: active && recordingNode != "", DvrStatus: recordingStatus, DvrRecordingNodeId: recordingNode,
			InternalName: internalName, StreamInternalName: streamInternalName,
			DvrLatestChapterPlaybackId: latestChapter,
		}, nil
	}

	// Authoritative cluster = where the bytes actually live. NULL preserves
	// the prior origin-as-storage semantic for rows written before delegation
	// existed.
	if authoritativeCluster.Valid && authoritativeCluster.String != "" {
		log = log.WithField("authoritative_cluster", authoritativeCluster.String)
		// Redirect when this Foghorn pool can't sign URLs against the
		// authoritative cluster's bucket. Uses the unified ownership rule
		// (served + backing tuple match) so a pool serving the cluster but
		// configured against a different S3 still redirects rather than
		// signing against the wrong endpoint.
		if !s.canLocallyMintFor(ctx, tenantID, authoritativeCluster.String) {
			log.Info("PrepareArtifact: storage owned elsewhere — redirecting")
			redirect := &foghornfederationpb.PrepareArtifactResponse{
				RedirectClusterId: authoritativeCluster.String,
			}
			// The cell that published the object names its version even when
			// another cluster stores it: a cell told of a replaced version asks
			// the origin which version is current, and the storage cell only
			// holds a pointer. Callers that follow the redirect take size and
			// URLs from the storage cell's own answer.
			if strings.EqualFold(strings.TrimSpace(syncStatus), "synced") && recordedObjectKey != "" && sizeBytes.Valid && sizeBytes.Int64 > 0 {
				redirect.SizeBytes = uint64(sizeBytes.Int64)
				redirect.ObjectVersion = control.ObjectVersion(recordedObjectKey)
			}
			return redirect, nil
		}
	}

	location := strings.ToLower(strings.TrimSpace(storageLocation))
	syncSt := strings.ToLower(strings.TrimSpace(syncStatus))

	if syncSt != "synced" {
		switch location {
		case "local", "freezing":
			// Not yet on S3 — but the canonical file may exist on a
			// local origin node and be servable via cross-cluster
			// peer-relay. Mint a node-specific URL + opaque grant and
			// hand it back to the requesting cluster, which forwards it
			// opaquely into its own RelayResolveResponse. Recursion
			// invariant: this is local-only; we never return another
			// peer's peer URL.
			if pr, ok := s.maybePeerRelay(ctx, tenantID, hash, format, artifactType, streamInternalName, req.GetRequestingCluster(), log); ok {
				log.Info("PrepareArtifact: returning peer-relay URL for hot-but-unsynced artifact")
				resp := &foghornfederationpb.PrepareArtifactResponse{
					Ready:              true,
					Format:             format,
					InternalName:       internalName,
					StreamInternalName: streamInternalName,
					TracksJson:         descriptor.TracksJson,
					PeerRelayUrl:       pr.url,
					PeerRelayDtshUrl:   pr.dtshURL,
					PeerRelayGrantId:   pr.grantID,

					PeerRelaySourceClusterId: pr.clusterID,
				}
				if sizeBytes.Valid && sizeBytes.Int64 > 0 {
					resp.SizeBytes = uint64(sizeBytes.Int64)
				}
				return resp, nil
			}
			log.Info("PrepareArtifact: no hot peer-relay node and not yet on S3; refusing")
			return &foghornfederationpb.PrepareArtifactResponse{Ready: false}, nil
		case "s3":
			log.WithFields(logging.Fields{"storage_location": location, "sync_status": syncSt}).Warn("PrepareArtifact: metadata drift detected")
			return &foghornfederationpb.PrepareArtifactResponse{Error: "artifact metadata inconsistent: s3 location without synced status"}, nil
		default:
			// A failed upload or processing run, and an artifact still being
			// produced, leave the row without a storage location; name those states
			// so the asking cell answers failed or not-yet-ready content.
			if st, stErr := foghorndb.New(s.db).GetArtifactStatusForTenant(ctx, foghorndb.GetArtifactStatusForTenantParams{
				ArtifactHash: hash, TenantID: tenantID,
			}); stErr == nil {
				if strings.EqualFold(st.String, "failed") {
					return &foghornfederationpb.PrepareArtifactResponse{Error: control.PrepareArtifactFailedRefusal}, nil
				}
				if control.StoredArtifactInProduction(artifactType, st.String, location) {
					return &foghornfederationpb.PrepareArtifactResponse{Error: control.PrepareArtifactNotReadyRefusal}, nil
				}
			}
			return &foghornfederationpb.PrepareArtifactResponse{Error: "artifact in unexpected state: " + location}, nil
		}
	}

	artType := artifacts.CanonicalByteKind(artifactType)
	if req.GetArtifactType() != "" {
		requestedType := artifacts.CanonicalByteKind(req.GetArtifactType())
		if !artifacts.SameByteKind(requestedType, artType) {
			return &foghornfederationpb.PrepareArtifactResponse{Error: "artifact type mismatch"}, nil
		}
		artType = requestedType
	}

	switch artType {
	case "clip", "vod":
		if s.s3Client == nil {
			return &foghornfederationpb.PrepareArtifactResponse{Error: "origin storage not configured"}, nil
		}
		// Consume the RECORDED canonical key (vod_metadata.s3_key / sync_object_key) — the exact object
		// the writer PUT to — never a reconstructed key that could diverge. A synced clip/VOD without a
		// recorded key is an inconsistent row: fail closed rather than presign a guessed object.
		if recordedObjectKey == "" {
			log.WithField("artifact_type", artType).Warn("PrepareArtifact: synced artifact has no recorded object key; refusing")
			return &foghornfederationpb.PrepareArtifactResponse{Error: "artifact has no recorded storage object key"}, nil
		}
		s3Key := recordedObjectKey
		presignedURL, err := s.s3Client.GeneratePresignedGET(s3Key, federatedPresignTTL)
		if err != nil {
			log.WithError(err).Error("Failed to generate presigned GET for artifact")
			return &foghornfederationpb.PrepareArtifactResponse{Error: "failed to generate download URL"}, nil
		}
		var size uint64
		var dtshURL string
		if descriptor.DtshSynced && descriptor.DtshKey != "" {
			dtshURL, err = s.s3Client.GeneratePresignedGET(descriptor.DtshKey, federatedPresignTTL)
			if err != nil {
				log.WithError(err).Error("Failed to generate presigned GET for artifact index")
				return &foghornfederationpb.PrepareArtifactResponse{Error: "failed to generate index download URL"}, nil
			}
		}
		if sizeBytes.Valid && sizeBytes.Int64 > 0 {
			size = uint64(sizeBytes.Int64)
		}
		log.WithField("artifact_type", artType).Info("PrepareArtifact: presigned URL generated")
		return &foghornfederationpb.PrepareArtifactResponse{
			Url:                presignedURL,
			DtshUrl:            dtshURL,
			SizeBytes:          size,
			Ready:              true,
			Format:             format,
			InternalName:       internalName,
			StreamInternalName: streamInternalName,
			TracksJson:         descriptor.TracksJson,
			ObjectVersion:      control.ObjectVersion(s3Key),
		}, nil

	default:
		return &foghornfederationpb.PrepareArtifactResponse{Error: "unknown artifact type: " + artType}, nil
	}
}

// maybePeerRelay constructs a peer-relay URL + capability grant pointing at
// the local origin node that holds the canonical full file for the named
// artifact, when one exists. Called from PrepareArtifact to serve
// cross-cluster requests for hot-but-unsynced artifacts without
// waiting for S3 sync.
//
// Returns ok=false when:
//   - no local artifact_nodes row qualifies (role='origin',
//     is_complete=true, not orphaned, on a cluster that may serve the tenant);
//   - the origin node has no base_url to address.
//
// The grant is minted + stored on THIS (origin) cluster's Foghorn, which is
// also the cluster whose edge will later authorize the pull. The requesting
// cluster forwards the grant id opaquely.
//
// Recursion invariant: this only looks up LOCAL origin rows. We never
// return a peer URL that points at another cluster's relay — the
// caller would then chain to a peer that points back at us in the
// pathological case.
type peerRelayResult struct {
	url     string
	dtshURL string
	grantID string
	// clusterID is the registered cluster of the peer node.
	clusterID string
}

func (s *FederationServer) maybePeerRelay(ctx context.Context, tenantID, artifactHash, format, artifactType, streamInternalName, requestingCluster string, log logrus.FieldLogger) (peerRelayResult, bool) {
	if s.db == nil {
		return peerRelayResult{}, false
	}
	// COALESCE base_url from node_outputs — RegisterOriginArtifact
	// doesn't populate per-row base_url (the StoredArtifact heartbeat
	// proto is per-artifact, not per-node). node_outputs is the
	// canonical per-node URL store updated by NodeLifecycle. Without
	// the JOIN, processed VOD output + DVR chapter VOD rows would
	// have empty base_url here and silently fall through to S3.
	originRow, found, err := control.FreshRelayOrigin(ctx, s.db, tenantID, artifactHash, "")
	if err != nil {
		warnUnlessCallerCancelled(ctx, log.WithError(err), err, "PrepareArtifact peer-relay lookup failed")
		return peerRelayResult{}, false
	}
	if !found {
		return peerRelayResult{}, false
	}
	originNodeID, baseURL := originRow.NodeID, originRow.BaseUrl
	path := peerRelayArtifactPath(artifactType, artifactHash, format, streamInternalName)
	if path == "" {
		return peerRelayResult{}, false
	}
	origin, err := control.PeerRelayOrigin(ctx, s.db, originNodeID, baseURL)
	if err != nil {
		warnUnlessCallerCancelled(ctx, log.WithError(err).WithField("origin_node_id", originNodeID), err, "PrepareArtifact peer-relay origin lookup failed")
		return peerRelayResult{}, false
	}
	if origin == "" {
		return peerRelayResult{}, false
	}
	// One grant authorizes both the media URL and its .dtsh sidecar. Stored on
	// this origin cluster's Foghorn; its own edge validates it via
	// AuthorizeRelayPull when the requesting cluster's relay pulls.
	dtshPath := path + ".dtsh"
	grantID, grantErr := control.MintRelayGrant(artifactHash, originNodeID, []string{path, dtshPath})
	if grantErr != nil {
		log.WithError(grantErr).Warn("PrepareArtifact mint peer-relay grant failed")
		return peerRelayResult{}, false
	}
	return peerRelayResult{url: origin + path, dtshURL: origin + dtshPath, grantID: grantID, clusterID: control.LocalRelaySource(originNodeID).ClusterID}, true
}

// peerRelayArtifactPath mirrors Helmsman's per-kind route layout so the
// peer URL we hand back lines up with where the origin node's relay
// actually serves bytes.
//
//	vod/chapter → /internal/artifact/vod/<hash>.<ext>     (flat)
//	clip → /internal/artifact/clip/<stream>/<hash>.<ext>  (nested)
//
// Returns "" on empty format (fail closed, matching the local relay URL
// builder — minting a grant for a fabricated .mp4 path would serve wrong bytes
// or 404 when the artifact is mkv/webm), on an empty stream for a clip (the
// nested route requires it), or on an unsupported artifact type.
func peerRelayArtifactPath(artifactType, artifactHash, format, streamInternalName string) string {
	ext := strings.TrimPrefix(strings.TrimSpace(format), ".")
	if ext == "" {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(artifactType)) {
	case "clip":
		stream := strings.TrimSpace(streamInternalName)
		if stream == "" {
			return ""
		}
		// Encode the stream segment with the shared stream-name codec, as the
		// local relay-URL builder (triggers/relay_url.go) does, so the minted
		// grant path and the path the peer actually requests are byte-identical.
		return "/internal/artifact/clip/" + mist.EncodeStreamNamePath(stream) + "/" + artifactHash + "." + ext
	case "vod", "chapter", "":
		return "/internal/artifact/vod/" + artifactHash + "." + ext
	default:
		return ""
	}
}

// MintStorageURLs issues presigned PUT URLs for an upload that the
// requesting Foghorn cannot mint locally. The callee MUST own the named
// target storage cluster (served + S3 backing tuple match) and the artifact
// MUST belong to the requesting tenant. VOD multipart create/complete/abort
// is not exposed via this RPC; callers requesting that flow are rejected.
func (s *FederationServer) MintStorageURLs(ctx context.Context, req *foghornfederationpb.MintStorageURLsRequest) (*foghornfederationpb.MintStorageURLsResponse, error) {
	if err := s.authorizeFederationUnary(ctx, "MintStorageURLs", req); err != nil {
		return nil, err
	}
	// Storage writes are governed by the same all-or-nothing federation gate.
	if s.federationMutationsDisabled() {
		s.recordStorageMint("federation_mutations_disabled")
		return &foghornfederationpb.MintStorageURLsResponse{Accepted: false, Reason: "federation_mutations_disabled"}, nil
	}
	if req.GetTenantId() == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if req.GetTargetClusterId() == "" {
		return nil, status.Error(codes.InvalidArgument, "target_cluster_id required")
	}
	if req.GetArtifactType() == "" {
		return nil, status.Error(codes.InvalidArgument, "artifact_type required")
	}
	if req.GetArtifactKey() == "" {
		return nil, status.Error(codes.InvalidArgument, "artifact_key required")
	}
	if req.GetOp() == foghornfederationpb.MintStorageURLsRequest_OPERATION_UNSPECIFIED {
		return nil, status.Error(codes.InvalidArgument, "op required")
	}

	log := s.logger.WithFields(logging.Fields{
		"tenant_id":          req.GetTenantId(),
		"requesting_cluster": req.GetRequestingCluster(),
		"target_cluster":     req.GetTargetClusterId(),
		"artifact_type":      req.GetArtifactType(),
		"op":                 req.GetOp().String(),
	})

	// Storage ownership — the authoritative claim.
	if !s.canLocallyMintFor(ctx, req.GetTenantId(), req.GetTargetClusterId()) {
		log.Warn("MintStorageURLs: this Foghorn does not own the target storage cluster for this tenant")
		s.recordStorageMint("storage_not_owned_here")
		return &foghornfederationpb.MintStorageURLsResponse{Accepted: false, Reason: "storage_not_owned_here"}, nil
	}
	if s.s3Client == nil {
		log.Warn("MintStorageURLs: ownership claim accepted but s3 client is nil (configuration race)")
		s.recordStorageMint("s3_error")
		return &foghornfederationpb.MintStorageURLsResponse{Accepted: false, Reason: "s3_error"}, nil
	}

	// Thumbnail minting is the only supported federated write: its upload is consumed immediately by the
	// caller from the returned S3Key, with no completion round trip. Any other artifact type is rejected
	// at the protocol boundary (a delegated freeze has no cross-cluster completion path, so the
	// storage-owning Foghorn's row would strand at `pending`).
	artType := strings.ToLower(strings.TrimSpace(req.GetArtifactType()))
	op := req.GetOp()
	if artType != "thumbnail" {
		s.recordStorageMint("federated_artifact_freeze_unsupported")
		return &foghornfederationpb.MintStorageURLsResponse{Accepted: false, Reason: "federated_artifact_freeze_unsupported"}, nil
	}
	if op != foghornfederationpb.MintStorageURLsRequest_OPERATION_PUT_SINGLE {
		s.recordStorageMint("unsupported_operation")
		return &foghornfederationpb.MintStorageURLsResponse{Accepted: false, Reason: "unsupported_operation"}, nil
	}

	// Tenant ownership + asset context: try local foghorn.artifacts first,
	// fall back to Commodore (ResolveInternalName for live thumbs, Resolve*Hash
	// for vod/clip thumbs). This is the tenant boundary — a caller may only mint
	// against a stream/artifact its tenant owns.
	if _, ok := s.resolveMintArtifactContext(ctx, req); !ok {
		s.recordStorageMint("tenant_mismatch")
		return &foghornfederationpb.MintStorageURLsResponse{Accepted: false, Reason: "tenant_mismatch"}, nil
	}

	// Only thumbnail minting reaches here (the artifact-type guard above fails all others closed).
	// artifact_key is "<streamID-or-artifactHash>/<filename>". Use the caller-provided key directly —
	// both live (streamID) and vod/clip (artifact_hash) shapes match the existing S3 layout
	// `thumbnails/<key>/<file>` produced by processThumbnailUploadRequest.
	expiry := 15 * time.Minute
	s3Key := "thumbnails/" + req.GetArtifactKey()
	url, err := s.s3Client.GeneratePresignedPUT(s3Key, expiry)
	if err != nil {
		log.WithError(err).Error("GeneratePresignedPUT failed")
		s.recordStorageMint("s3_error")
		return &foghornfederationpb.MintStorageURLsResponse{Accepted: false, Reason: "s3_error"}, nil
	}
	s.recordStorageMint("accepted")
	return &foghornfederationpb.MintStorageURLsResponse{
		Accepted:         true,
		S3Key:            s3Key,
		PresignedPutUrl:  url,
		UrlExpirySeconds: uint32(expiry.Seconds()),
	}, nil
}

// DeleteStorageObjects handles a peer Foghorn pool asking us to delete an
// artifact's S3 bytes from our local backing. The caller resolves the
// deletion target (s3_key for clip/vod, s3_prefix for dvr/thumbnail) from its own
// authoritative artifact row and passes it on the wire; we validate
// ownership/tenant/path-shape and operate on exactly the supplied target.
//
// We never reconstruct the target from a local foghorn.artifacts row:
// rows here may be cache-healed stubs that lack vod_metadata.s3_key or
// other delete-critical fields. Trusting them would risk wrong-key
// deletes or silent leaks.
//
// NotFound on the supplied target → accepted=true (idempotent retries).
// Auth, ownership, and shape failures are NEVER collapsed into not-found
// success.
func (s *FederationServer) DeleteStorageObjects(ctx context.Context, req *foghornfederationpb.DeleteStorageObjectsRequest) (*foghornfederationpb.DeleteStorageObjectsResponse, error) {
	if err := s.authorizeFederationUnary(ctx, "DeleteStorageObjects", req); err != nil {
		return nil, err
	}
	// Cross-cluster deletion is available only inside the enabled provider-operated federation trust boundary.
	if s.federationMutationsDisabled() {
		s.logger.WithField("requesting_cluster", req.GetRequestingCluster()).
			Warn("DeleteStorageObjects: federation surface is disabled")
		return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "federation_mutations_disabled"}, nil
	}
	if req.GetTenantId() == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if req.GetTargetClusterId() == "" {
		return nil, status.Error(codes.InvalidArgument, "target_cluster_id required")
	}
	if req.GetArtifactType() == "" {
		return nil, status.Error(codes.InvalidArgument, "artifact_type required")
	}
	if req.GetArtifactHash() == "" {
		return nil, status.Error(codes.InvalidArgument, "artifact_hash required")
	}

	log := s.logger.WithFields(logging.Fields{
		"tenant_id":          req.GetTenantId(),
		"requesting_cluster": req.GetRequestingCluster(),
		"target_cluster":     req.GetTargetClusterId(),
		"artifact_type":      req.GetArtifactType(),
		"artifact_hash":      req.GetArtifactHash(),
	})

	if !s.canLocallyMintFor(ctx, req.GetTenantId(), req.GetTargetClusterId()) {
		log.Warn("DeleteStorageObjects: this Foghorn does not own the target storage cluster for this tenant")
		return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "storage_not_owned_here"}, nil
	}
	if s.s3Client == nil {
		log.Warn("DeleteStorageObjects: ownership claim accepted but s3 client is nil (configuration race)")
		return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "s3_error"}, nil
	}

	artType := strings.ToLower(strings.TrimSpace(req.GetArtifactType()))
	tenantPrefix := func(top string) string {
		return top + "/" + req.GetTenantId() + "/"
	}

	hash := strings.TrimSpace(req.GetArtifactHash())

	switch artType {
	case "clip":
		key := strings.TrimSpace(req.GetS3Key())
		if key == "" {
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "missing_target"}, nil
		}
		// Defense-in-depth: refuse keys outside the caller's tenant
		// namespace AND keys whose basename doesn't bind to artifact_hash.
		// Without the hash check, a same-tenant request for clip c1 could
		// delete clip c2's bytes by submitting c2's key.
		if !strings.HasPrefix(key, "clips/") || !strings.HasPrefix(key, tenantPrefix("clips")) || !clipKeyMatchesHash(key, hash) {
			log.WithField("supplied_key", key).Warn("DeleteStorageObjects: supplied clip s3_key doesn't bind to expected tenant+hash")
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "invalid_target_shape"}, nil
		}
		if !s.tenantMatchesLocalRow(ctx, hash, req.GetTenantId()) {
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "tenant_mismatch"}, nil
		}
		if err := s.s3Client.Delete(ctx, key); err != nil {
			log.WithError(err).WithField("key", key).Error("DeleteStorageObjects: s3 delete failed")
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "s3_error"}, nil
		}
		return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: true}, nil

	case "vod", "chapter":
		// Deletion operates on the EXACT caller-supplied key (validated below to bind to the caller's tenant
		// namespace + artifact hash). The cleaner sends the main, .dtsh, and pending keys as SEPARATE requests,
		// so each must delete its own supplied object — the owner MUST NOT collapse them onto one resolved key.
		// NOTE: a cross-provider caller whose backend PREFIX differs from this provider's cannot form a correct
		// key here, so this owner handles only same-provider keys; provider-relative
		// active_object_key/active_dtsh_key transfer is not modeled.
		key := strings.TrimSpace(req.GetS3Key())
		if key == "" {
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "missing_target"}, nil
		}
		if !strings.HasPrefix(key, "vod/") || !strings.HasPrefix(key, tenantPrefix("vod")) || !vodKeyMatchesHash(key, req.GetTenantId(), hash) {
			log.WithField("supplied_key", key).Warn("DeleteStorageObjects: supplied vod s3_key doesn't bind to expected tenant+hash")
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "invalid_target_shape"}, nil
		}
		if !s.tenantMatchesLocalRow(ctx, hash, req.GetTenantId()) {
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "tenant_mismatch"}, nil
		}
		if err := s.s3Client.Delete(ctx, key); err != nil {
			log.WithError(err).WithField("key", key).Error("DeleteStorageObjects: s3 delete failed")
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "s3_error"}, nil
		}
		return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: true}, nil

	case "dvr":
		prefix := strings.TrimSpace(req.GetS3Prefix())
		if prefix == "" {
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "missing_target"}, nil
		}
		if !strings.HasPrefix(prefix, "dvr/") || !strings.HasPrefix(prefix, tenantPrefix("dvr")) || !dvrPrefixMatchesHash(prefix, hash) {
			log.WithField("supplied_prefix", prefix).Warn("DeleteStorageObjects: supplied dvr s3_prefix doesn't bind to expected tenant+hash")
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "invalid_target_shape"}, nil
		}
		if !s.tenantMatchesLocalRow(ctx, hash, req.GetTenantId()) {
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "tenant_mismatch"}, nil
		}
		if _, err := s.s3Client.DeletePrefix(ctx, prefix); err != nil {
			log.WithError(err).WithField("prefix", prefix).Error("DeleteStorageObjects: s3 delete-prefix failed")
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "s3_error"}, nil
		}
		return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: true}, nil

	case "thumbnail":
		prefix := strings.TrimSpace(req.GetS3Prefix())
		expected := artifacts.BuildThumbnailPrefix(hash)
		if prefix != expected {
			log.WithField("supplied_prefix", prefix).Warn("DeleteStorageObjects: supplied thumbnail prefix does not bind to artifact_hash")
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "invalid_target_shape"}, nil
		}
		// Thumbnail keys are hash-scoped rather than tenant-prefixed. Bind the
		// authenticated request's tenant to the local artifact row before using
		// that hash as delete authority.
		if !s.tenantMatchesLocalRow(ctx, hash, req.GetTenantId()) {
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "tenant_mismatch"}, nil
		}
		if _, err := s.s3Client.DeletePrefix(ctx, prefix); err != nil {
			log.WithError(err).WithField("prefix", prefix).Error("DeleteStorageObjects: thumbnail delete-prefix failed")
			return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "s3_error"}, nil
		}
		return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: true}, nil

	default:
		return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "unsupported_artifact_type"}, nil
	}
}

// clipKeyMatchesHash verifies a clip key's basename (before extension)
// equals the expected artifact_hash. Mirrors BuildClipS3Key's shape:
// `clips/<tenant>/<stream>/<hash>.<format>`. Refuses keys without an
// extension or with a basename that doesn't equal hash.
func clipKeyMatchesHash(key, hash string) bool {
	if hash == "" {
		return false
	}
	slash := strings.LastIndexByte(key, '/')
	if slash < 0 || slash == len(key)-1 {
		return false
	}
	basename := key[slash+1:]
	dot := strings.IndexByte(basename, '.')
	if dot <= 0 {
		return false
	}
	return basename[:dot] == hash
}

// vodKeyMatchesHash verifies that the path segment after `vod/<tenant>/`
// equals the expected artifact_hash. Mirrors BuildVodS3Key's shape:
// `vod/<tenant>/<artifact_hash>/<filename>`.
func vodKeyMatchesHash(key, tenantID, hash string) bool {
	if hash == "" || tenantID == "" {
		return false
	}
	prefix := "vod/" + tenantID + "/"
	if !strings.HasPrefix(key, prefix) {
		return false
	}
	rest := key[len(prefix):]
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		// No filename component; refuse — tenant-wide deletes are not
		// what this RPC is for.
		return false
	}
	return rest[:slash] == hash
}

// dvrPrefixMatchesHash verifies the supplied DVR prefix's last non-empty
// segment equals the expected artifact_hash. Mirrors BuildDVRS3Key's
// shape: `dvr/<tenant>/<stream>/<hash>` (BuildDVRS3Key does not append
// a trailing slash; tolerate one if present so callers that add it
// don't break).
func dvrPrefixMatchesHash(prefix, hash string) bool {
	if hash == "" {
		return false
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	slash := strings.LastIndexByte(trimmed, '/')
	if slash < 0 || slash == len(trimmed)-1 {
		return false
	}
	return trimmed[slash+1:] == hash
}

// tenantMatchesLocalRow FAILS CLOSED: it returns true only when a local foghorn.artifacts row for the hash
// exists AND its tenant_id matches the claimed tenant. A missing row, a NULL tenant, or a nil DB all return
// false — a destructive delete must bind to a positive local tenant match, not proceed on absence.
func (s *FederationServer) tenantMatchesLocalRow(ctx context.Context, artifactHash, claimedTenant string) bool {
	// No DB, local row, or tenant means ownership cannot be proved, so reject instead of trusting request shape.
	if s.db == nil {
		return false
	}
	rowTenant, err := foghorndb.New(s.db).LocalArtifactTenant(ctx, artifactHash)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.logger.WithError(err).WithField("artifact_hash", artifactHash).Warn("DeleteStorageObjects: failed to read local tenant for cross-check")
		}
		return false
	}
	return rowTenant == claimedTenant
}

// mintArtifactContext is what resolveMintArtifactContext returns to the
// MintStorageURLs handler — the bundle of fields the per-type S3 key
// builders need. ok=false means the asset could not be authoritatively
// bound to the requested tenant; the handler then rejects with
// tenant_mismatch.
type mintArtifactContext struct {
	tenantID        string
	streamName      string // stream_internal_name (clip/dvr); not populated for vod or live thumb
	internalName    string // artifact routing name (clip/dvr/vod); empty for live thumb
	originClusterID string // cluster that originally created this artifact (for cache-heal row)
	streamID        string // public stream ID; populated for live thumbnails (used to validate artifact_key prefix)
}

// resolveMintArtifactContext resolves the tenant/asset context for a thumbnail mint (the only supported
// MintStorageURLs write). Live thumbnails resolve via stream state / ResolveInternalName; vod/clip
// thumbnails resolve their parent artifact by hash. It fast-paths the local foghorn.artifacts row when
// present and falls back to Commodore when missing, healing a lifecycle row (vod/clip only; live
// thumbnails have no DB row by design) so subsequent delegated mints fast-path locally.
func (s *FederationServer) resolveMintArtifactContext(ctx context.Context, req *foghornfederationpb.MintStorageURLsRequest) (mintArtifactContext, bool) {
	if req.GetStreamInternalName() != "" {
		return s.resolveLiveThumbnailContext(ctx, req)
	}

	// VOD/clip thumbnail: artifact_key is "<parent_hash>/<filename>"; strip the file suffix.
	lookupHash := req.GetArtifactKey()
	if before, _, ok := strings.Cut(lookupHash, "/"); ok && before != "" {
		lookupHash = before
	}
	if lookupHash == "" {
		return mintArtifactContext{}, false
	}

	resolver := identity.Default()
	if resolver == nil {
		return mintArtifactContext{}, false
	}

	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	id, err := resolver.ResolveArtifact(rctx, lookupHash, "") // any parent kind
	if err != nil {
		return mintArtifactContext{}, false
	}
	// Tenant guard: an unknown hash and another tenant's hash must be indistinguishable to the caller.
	if id.TenantID != req.GetTenantId() {
		return mintArtifactContext{}, false
	}
	// A chapter is a playback identity backed by VOD bytes. Normalize at this
	// storage boundary so both freshly minted chapter identities and legacy VOD
	// rows follow the same thumbnail path.
	byteKind := artifacts.CanonicalByteKind(id.Kind)
	if byteKind != "clip" && byteKind != "dvr" && byteKind != "vod" {
		return mintArtifactContext{}, false
	}
	ctxOut := mintArtifactContext{
		tenantID:        id.TenantID,
		streamName:      id.StreamInternalName,
		internalName:    id.InternalName,
		originClusterID: id.OriginClusterID,
	}
	// When the system of record (not a local row) attributed the artifact, heal a lifecycle row so
	// subsequent delegated mints fast-path locally.
	if id.Source == "commodore" {
		s.healMintArtifactRow(ctx, lookupHash, byteKind, ctxOut)
	}
	return ctxOut, true
}

// resolveLiveThumbnailContext handles the live-thumbnail branch: stream
// state is the fast path, Commodore.ResolveInternalName the fallback.
// Validates both tenant AND that the request's artifact_key prefix matches
// the resolved stream_id — without that prefix check, a caller could
// request another stream's thumbnail key by setting artifact_key to that
// stream's UUID while still passing their own tenant's
// stream_internal_name in the request.
func (s *FederationServer) resolveLiveThumbnailContext(ctx context.Context, req *foghornfederationpb.MintStorageURLsRequest) (mintArtifactContext, bool) {
	wantStreamID, _, ok := strings.Cut(req.GetArtifactKey(), "/")
	if !ok || wantStreamID == "" {
		s.logger.WithField("artifact_key", req.GetArtifactKey()).Warn("live thumbnail artifact_key missing <streamID>/<file> shape")
		return mintArtifactContext{}, false
	}

	// The identity facade layers local stream state (fast path) over the
	// registry/Commodore — the storage Foghorn pool usually does NOT have
	// the live ingest stream in its in-memory state, so the deeper layers
	// are the common case here.
	resolver := identity.Default()
	if resolver == nil {
		return mintArtifactContext{}, false
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	id, err := resolver.ResolveStream(rctx, req.GetStreamInternalName())
	if err != nil {
		return mintArtifactContext{}, false
	}
	if id.TenantID != req.GetTenantId() || id.StreamID == "" {
		return mintArtifactContext{}, false
	}
	if id.StreamID != wantStreamID {
		s.logger.WithFields(logging.Fields{
			"want_stream_id":   wantStreamID,
			"actual_stream_id": id.StreamID,
		}).Warn("live thumbnail artifact_key streamID does not match resolved stream record")
		return mintArtifactContext{}, false
	}
	return mintArtifactContext{tenantID: id.TenantID, streamID: id.StreamID}, true
}

// healMintArtifactRow inserts a minimal lifecycle row for an artifact the
// callee just learned about from Commodore. Mirrors the cache-heal
// processFreezePermissionRequest does on the producer side. Best-effort
// only — failures are logged but never propagated; the mint succeeds
// regardless.
func (s *FederationServer) healMintArtifactRow(ctx context.Context, artifactHash, artifactType string, mctx mintArtifactContext) {
	if s.db == nil {
		return
	}
	internalName := sql.NullString{String: mctx.internalName, Valid: mctx.internalName != ""}
	streamName := sql.NullString{String: mctx.streamName, Valid: mctx.streamName != ""}
	originCluster := sql.NullString{String: mctx.originClusterID, Valid: mctx.originClusterID != ""}
	if err := foghorndb.New(s.db).InsertMintArtifactShell(ctx, foghorndb.InsertMintArtifactShellParams{
		ArtifactHash: artifactHash, ArtifactType: artifactType, TenantID: mctx.tenantID,
		StreamInternalName: streamName, InternalName: internalName, OriginClusterID: originCluster,
	}); err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"artifact_type": artifactType,
		}).Warn("MintStorageURLs cache-heal insert failed")
	}
}

// CreateRemoteClip handles a peer cluster requesting clip creation on the origin.
// The origin has the live stream locally and can create the clip directly.
func (s *FederationServer) CreateRemoteClip(ctx context.Context, req *foghornfederationpb.RemoteClipRequest) (*foghornfederationpb.RemoteClipResponse, error) {
	if err := s.authorizeFederationUnary(ctx, "CreateRemoteClip", req); err != nil {
		return nil, err
	}
	// FAIL CLOSED with the mutation surface: this CREATES a clip artifact on behalf of a peer.
	if s.federationMutationsDisabled() {
		return nil, status.Error(codes.FailedPrecondition, "federation_mutations_disabled")
	}
	if req.GetStreamInternalName() == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_internal_name required")
	}
	if req.GetTenantId() == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if s.clipCreator == nil {
		return &foghornfederationpb.RemoteClipResponse{Accepted: false, Reason: "clip creation not available"}, nil
	}

	log := s.logger.WithFields(logging.Fields{
		"internal_name":      req.GetStreamInternalName(),
		"requesting_cluster": req.GetRequestingCluster(),
		"clip_hash":          req.GetClipHash(),
	})

	// Verify stream exists locally
	sm := state.DefaultManager()
	ss := sm.GetStreamState(req.GetStreamInternalName())
	if ss == nil || ss.Status != "live" {
		return &foghornfederationpb.RemoteClipResponse{Accepted: false, Reason: "stream not live on origin"}, nil
	}
	if ss.TenantID != "" && ss.TenantID != req.GetTenantId() {
		return &foghornfederationpb.RemoteClipResponse{Accepted: false, Reason: "stream tenant mismatch"}, nil
	}

	// Delegate to local clip creation — convert plain fields to optional pointers
	clipReq := &sharedpb.CreateClipRequest{
		StreamInternalName: req.GetStreamInternalName(),
		TenantId:           req.GetTenantId(),
		Format:             req.GetFormat(),
		Actor:              req.GetActor(),
	}
	if uid := req.GetUserId(); uid != "" {
		clipReq.UserId = &uid
	}
	if pid := req.GetPlaybackId(); pid != "" {
		clipReq.PlaybackId = &pid
	}
	if v := req.GetStartUnix(); v != 0 {
		clipReq.StartUnix = &v
	}
	if v := req.GetStopUnix(); v != 0 {
		clipReq.StopUnix = &v
	}
	if v := req.GetStartMs(); v != 0 {
		clipReq.StartMs = &v
	}
	if v := req.GetStopMs(); v != 0 {
		clipReq.StopMs = &v
	}
	if v := req.GetDurationSec(); v != 0 {
		clipReq.DurationSec = &v
	}
	clipResp, err := s.clipCreator.CreateClip(ctx, clipReq)
	if err != nil {
		log.WithError(err).Warn("Remote clip creation failed")
		return &foghornfederationpb.RemoteClipResponse{Accepted: false, Reason: err.Error()}, nil
	}

	log.WithField("clip_hash", clipResp.GetClipHash()).Info("Remote clip created on origin")
	return &foghornfederationpb.RemoteClipResponse{
		Accepted:      true,
		ClipHash:      clipResp.GetClipHash(),
		StorageNodeId: clipResp.GetNodeId(),
	}, nil
}

// CreateRemoteDVR retains the federation wire method, but its request cannot
// carry the complete owner-authorized recording policy required for a start.
func (s *FederationServer) CreateRemoteDVR(ctx context.Context, req *foghornfederationpb.RemoteDVRRequest) (*foghornfederationpb.RemoteDVRResponse, error) {
	if err := s.authorizeFederationUnary(ctx, "CreateRemoteDVR", req); err != nil {
		return nil, err
	}
	if s.federationMutationsDisabled() {
		return nil, status.Error(codes.FailedPrecondition, "federation_mutations_disabled")
	}
	return nil, status.Error(codes.Unimplemented, "recordings must be started through the stream owner's recording API")
}

// PeerChannel receives a peer's stream advertisements, lifecycle events,
// replication events and artifact advertisements. Declared bidirectional, it is
// used in one direction: this side never sends, and the dialing side's recvLoop
// only drains. The cluster id the first frame claims is bound to the caller's
// internal-CA identity before any frame is applied (authenticatePeerChannel),
// and each handler binds what it stores to the channel rather than to the
// payload's claim.
func (s *FederationServer) PeerChannel(stream foghornfederationpb.FoghornFederation_PeerChannelServer) error {
	ctx := stream.Context()
	if err := requireFederationServiceAuth(ctx); err != nil {
		return err
	}
	// Telemetry and routing mutations are governed by the same all-or-nothing federation gate.
	if s.federationMutationsDisabled() {
		return status.Error(codes.FailedPrecondition, "federation_mutations_disabled")
	}

	var peerClusterID string
	var once sync.Once
	authenticated := false
	// Pinned by the first advertisement that names a cell; see advertisedCellIsPeers.
	channelCell := ""

	log := s.logger.WithField("rpc", "PeerChannel")

	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			log.WithField("peer_cluster", peerClusterID).Info("PeerChannel closed by peer")
			return nil
		}
		if err != nil {
			if status.Code(err) == codes.Canceled {
				return nil
			}
			return err
		}

		once.Do(func() {
			peerClusterID = msg.ClusterId
			log = log.WithField("peer_cluster", peerClusterID)
			log.Info("PeerChannel established")
		})
		if peerClusterID == "" {
			return status.Error(codes.InvalidArgument, "cluster_id required in first peer message")
		}
		if peerClusterID == s.clusterID {
			return status.Error(codes.InvalidArgument, "cannot open PeerChannel to own cluster")
		}
		if msg.ClusterId != "" && msg.ClusterId != peerClusterID {
			return status.Error(codes.PermissionDenied, "cluster_id mismatch on peer channel")
		}
		if !authenticated {
			if err := s.authenticatePeerCaller(ctx, "PeerChannel", peerClusterID); err != nil {
				return err
			}
			authenticated = true
			log.Info("PeerChannel identity established")
		}

		switch payload := msg.Payload.(type) {
		case *foghornfederationpb.PeerMessage_ReplicationEvent:
			s.handleReplicationEvent(ctx, peerClusterID, payload.ReplicationEvent)

		case *foghornfederationpb.PeerMessage_StreamLifecycle:
			s.handleStreamLifecycle(ctx, peerClusterID, payload.StreamLifecycle)

		case *foghornfederationpb.PeerMessage_StreamAd:
			s.handleStreamAdvertisement(ctx, peerClusterID, payload.StreamAd, &channelCell)

		case *foghornfederationpb.PeerMessage_ArtifactAd:
			s.handleArtifactAdvertisement(ctx, peerClusterID, payload.ArtifactAd)

		case *foghornfederationpb.PeerMessage_EdgeTelemetry,
			*foghornfederationpb.PeerMessage_ClusterSummary,
			*foghornfederationpb.PeerMessage_PeerHeartbeat,
			*foghornfederationpb.PeerMessage_CapacitySummary:
			// Accepted on the wire and deliberately not stored. These fed the
			// legacy remote-edge scoring path; cross-cell routing now asks the
			// peer's placement service directly, so caching them served nothing
			// and cost a Redis write per node per interval. A peer still on
			// older code may send them, so they are consumed silently rather
			// than logged as unknown.

		default:
			log.Warn("Unknown PeerMessage payload type, ignoring")
		}
	}
}

func (s *FederationServer) handleReplicationEvent(ctx context.Context, peerClusterID string, r *foghornfederationpb.ReplicationEvent) {
	if r == nil {
		return
	}
	if reason := s.replicationEventRefusal(peerClusterID, r); reason != "" {
		s.logger.WithFields(logging.Fields{
			"peer_cluster":  peerClusterID,
			"stream":        r.GetStreamName(),
			"media_cluster": r.GetClusterId(),
			"control_cell":  r.GetControlCellId(),
			"reason":        reason,
		}).Warn("Rejected replication event")
		return
	}
	entry := &RemoteReplicationEntry{
		StreamName:     r.StreamName,
		NodeID:         r.NodeId,
		ClusterID:      peerClusterID,
		ControlCellID:  strings.TrimSpace(r.GetControlCellId()),
		MediaClusterID: strings.TrimSpace(r.GetClusterId()),
		BaseURL:        r.BaseUrl,
		DTSCURL:        r.DtscUrl,
		Available:      r.Available,
		UpdatedAt:      time.Now().Unix(),
	}
	if err := s.cache.SetRemoteReplication(ctx, peerClusterID, entry); err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"peer_cluster": peerClusterID,
			"stream":       r.StreamName,
			"available":    r.Available,
		}).Warn("Failed to cache remote replication event")
	}
}

// replicationEventRefusal explains why a peer's replication event is not
// cached, or returns "" to cache it. Loop prevention refuses a pull from any
// cluster or cell a cached event names, so every name in the event must be the
// sending peer's own: its control cell, and a media cluster that is the peer
// itself or one Quartermaster places in the peer's cell. The stream must be one
// this cell knows, for a tenant the peer is not known to lack.
func (s *FederationServer) replicationEventRefusal(peerClusterID string, r *foghornfederationpb.ReplicationEvent) string {
	if strings.TrimSpace(r.GetStreamName()) == "" {
		return "no stream"
	}
	if !s.peerKnown(peerClusterID) {
		return "sender is not a known peer"
	}
	peerCell := peerClusterID
	if authority, ok := s.peerCellAuthority(); ok {
		if known, found := authority.PeerControlCell(peerClusterID); found {
			peerCell = known
		}
	}
	if cell := strings.TrimSpace(r.GetControlCellId()); cell != "" && !s.peerOwnsCell(peerClusterID, cell) {
		return "control cell is not the sender's"
	}
	if media := strings.TrimSpace(r.GetClusterId()); media != "" && media != peerClusterID {
		if media == s.clusterID || (s.isServedCluster != nil && s.isServedCluster(media)) {
			return "media cluster is this cell's own"
		}
		authority, ok := s.peerCellAuthority()
		if !ok {
			return "no peer control-cell authority"
		}
		if cell, found := authority.PeerControlCell(media); !found || cell != peerCell {
			return "media cluster is not in the sender's cell"
		}
	}
	registry := control.StreamRegistryInstance
	if registry == nil {
		return "no stream registry"
	}
	entry, found := registry.CachedSource(r.GetStreamName())
	if !found || strings.TrimSpace(entry.TenantID) == "" {
		return "stream is not known to this cell"
	}
	authority, ok := s.peerTenantAuthority()
	if !ok {
		return "no peer tenant authority"
	}
	if authority.PeerExcludesTenant(peerClusterID, entry.TenantID) {
		return "sender does not carry the stream's tenant"
	}
	return ""
}

func (s *FederationServer) handleStreamLifecycle(ctx context.Context, peerClusterID string, ev *foghornfederationpb.StreamLifecycleEvent) {
	if ev == nil || strings.TrimSpace(peerClusterID) == "" || strings.TrimSpace(ev.GetClusterId()) != peerClusterID {
		s.logger.WithFields(logging.Fields{
			"peer_cluster":    peerClusterID,
			"claimed_cluster": ev.GetClusterId(),
		}).Warn("Rejected stream lifecycle with mismatched PeerChannel identity")
		return
	}
	// An unattributable event must not deny ingest. This record is read back as
	// "the stream is already live on a peer" and refuses the publisher, so a peer
	// running stale code that omits the tenant would otherwise block ingest for
	// whatever stream name it names. Pairs with the producer-side tenant filter
	// in peer_manager, and mirrors the artifact advertisement guard below.
	tenantID := strings.TrimSpace(ev.GetTenantId())
	if tenantID == "" {
		s.logger.WithFields(logging.Fields{
			"peer_cluster":  peerClusterID,
			"internal_name": ev.GetInternalName(),
		}).Warn("Rejected stream lifecycle with no tenant attribution")
		return
	}
	// A cluster neither Quartermaster nor a stream membership names as a peer is
	// refused outright: a live record here refuses a publisher, and a caller
	// that is nobody's peer has no stream it could legitimately be carrying.
	if !s.peerKnown(peerClusterID) {
		s.logger.WithFields(logging.Fields{
			"peer_cluster":  peerClusterID,
			"tenant_id":     tenantID,
			"internal_name": ev.GetInternalName(),
		}).Warn("Rejected stream lifecycle from a cluster that is not a known peer")
		return
	}
	// Refuse on positive knowledge that the peer does not carry the tenant. Not
	// knowing a known peer's scope is our own gap, and denying ingest over it
	// would be worse than accepting an event we cannot corroborate. Having no
	// source of peer scope at all is different: every claim would go unchecked,
	// so every event is refused, which leaves ingest admitted.
	authority, ok := s.peerTenantAuthority()
	if !ok {
		s.logger.WithFields(logging.Fields{
			"peer_cluster":  peerClusterID,
			"tenant_id":     tenantID,
			"internal_name": ev.GetInternalName(),
		}).Error("Rejected stream lifecycle: no peer tenant authority is wired")
		return
	}
	if authority.PeerExcludesTenant(peerClusterID, tenantID) {
		s.logger.WithFields(logging.Fields{
			"peer_cluster":  peerClusterID,
			"tenant_id":     tenantID,
			"internal_name": ev.GetInternalName(),
		}).Warn("Rejected stream lifecycle for a tenant the peer does not carry")
		return
	}
	if _, err := s.cache.ApplyRemoteStreamLifecycle(ctx, ev.GetTenantId(), ev.GetInternalName(), &RemoteLiveStreamEntry{
		ClusterID:      peerClusterID,
		TenantID:       ev.GetTenantId(),
		SourceRevision: ev.GetSourceRevision(),
		UpdatedAt:      time.Now().Unix(),
	}, ev.GetIsLive()); err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"peer_cluster":  peerClusterID,
			"internal_name": ev.GetInternalName(),
		}).Warn("Failed to apply remote stream lifecycle")
	}
}

func (s *FederationServer) handleArtifactAdvertisement(ctx context.Context, peerClusterID string, ad *foghornfederationpb.ArtifactAdvertisement) {
	if ad == nil {
		return
	}
	for _, loc := range ad.Artifacts {
		if loc.TenantId == "" {
			// Refuse to cache an ad we can't attribute to a tenant — a
			// peer running stale code could otherwise push artifacts with
			// empty tenant that this cluster would then surface to every
			// playback query regardless of scope. Receiver-side guard
			// pairs with the producer-side filter in peer_manager.
			s.logger.WithFields(logging.Fields{
				"peer_cluster":  peerClusterID,
				"artifact_hash": loc.ArtifactHash,
				"node_id":       loc.NodeId,
			}).Warn("handleArtifactAdvertisement: dropping ad with empty tenant")
			continue
		}
		entry := &RemoteArtifactEntry{
			ArtifactHash: loc.ArtifactHash,
			ArtifactType: loc.ArtifactType,
			NodeID:       loc.NodeId,
			BaseURL:      loc.BaseUrl,
			SizeBytes:    loc.SizeBytes,
			AccessCount:  loc.AccessCount,
			LastAccessed: loc.LastAccessed,
			GeoLat:       loc.GeoLat,
			GeoLon:       loc.GeoLon,
			UpdatedAt:    time.Now().Unix(),
			TenantID:     loc.TenantId,
		}
		if err := s.cache.SetRemoteArtifact(ctx, peerClusterID, entry); err != nil {
			s.logger.WithError(err).WithFields(logging.Fields{
				"peer_cluster":  peerClusterID,
				"artifact_hash": loc.ArtifactHash,
				"node_id":       loc.NodeId,
			}).Warn("Failed to cache remote artifact location")
		}
	}
}

func (s *FederationServer) handleStreamAdvertisement(_ context.Context, peerClusterID string, ad *foghornfederationpb.StreamAdvertisement, channelCell *string) {
	if ad == nil {
		return
	}
	cellID := strings.TrimSpace(ad.GetControlCellId())
	if cellID != "" && !s.advertisedCellIsPeers(peerClusterID, cellID, channelCell) {
		return
	}
	// An advertisement files a routable location and, for a stream this cell
	// does not know, creates the registry entry with its playback-ID index. The
	// tenant rules are those of handleStreamLifecycle: no unattributed stream,
	// and none for a tenant the peer is positively known not to carry.
	if !s.peerMayAdvertiseTenant(peerClusterID, ad) {
		return
	}
	if applyRegistryStreamAdvertisement(ad) {
		return
	}
	// applyRegistryStreamAdvertisement also reports false before the registry is
	// constructed. That is not the peer's fault, so only the missing-field case
	// earns the warning below.
	if cellID != "" {
		return
	}
	// Loud rather than silent: a peer that does not name its control cell has
	// its advertisements ignored, so cross-cell serving of that peer's streams
	// stops until it ships the field. Reported once per peer per interval, not
	// once per advertisement: a peer re-advertises every live stream every few
	// seconds, so an unthrottled line here is thousands an hour for the whole
	// rollout rather than a notice.
	if s.reportDroppedAdvertisement(peerClusterID) {
		s.logger.WithFields(logging.Fields{
			"peer_cluster":  peerClusterID,
			"internal_name": ad.GetInternalName(),
		}).Warn("Dropping stream advertisements from a peer that does not name its control cell")
	}
}

func (s *FederationServer) peerMayAdvertiseTenant(peerClusterID string, ad *foghornfederationpb.StreamAdvertisement) bool {
	tenantID := strings.TrimSpace(ad.GetTenantId())
	fields := logging.Fields{"peer_cluster": peerClusterID, "tenant_id": tenantID, "internal_name": ad.GetInternalName()}
	if tenantID == "" {
		s.logger.WithFields(fields).Warn("Rejected stream advertisement with no tenant attribution")
		return false
	}
	authority, ok := s.peerTenantAuthority()
	if !ok {
		s.logger.WithFields(fields).Error("Rejected stream advertisement: no peer tenant authority is wired")
		return false
	}
	if authority.PeerExcludesTenant(peerClusterID, tenantID) {
		s.logger.WithFields(fields).Warn("Rejected stream advertisement for a tenant the peer does not carry")
		return false
	}
	return true
}

// advertisedCellIsPeers reports whether a peer may file records under the control
// cell its advertisement names.
//
// The registry keys a federated Location on this cell, and withdrawing the last
// location for a stream tombstones the whole registry entry, so the cell is an
// authority claim and not a label: a peer may file records only under its own
// cell (peerOwnsCell). The cell is also pinned to the channel, so a single
// connection cannot file records under one cell and then withdraw another's.
func (s *FederationServer) advertisedCellIsPeers(peerClusterID, cellID string, channelCell *string) bool {
	if !s.peerOwnsCell(peerClusterID, cellID) {
		return false
	}
	if channelCell == nil {
		return true
	}
	if *channelCell == "" {
		*channelCell = cellID
		return true
	}
	if *channelCell != cellID {
		s.logger.WithFields(logging.Fields{
			"peer_cluster": peerClusterID,
			"claimed_cell": cellID,
			"channel_cell": *channelCell,
		}).Warn("Refusing stream advertisement that changes the control cell mid-channel")
		return false
	}
	return true
}

func (s *FederationServer) peerTenantAuthority() (PeerTenantAuthority, bool) {
	authority, ok := s.peerManager.(PeerTenantAuthority)
	if !ok || isNilDependency(authority) {
		return nil, false
	}
	return authority, true
}

// peerOwnsCell reports whether a peer cluster may speak for a control cell.
// Positive knowledge decides where it exists: Quartermaster's peer census and
// stream memberships place a peer cluster in its cell, and it may not name
// another. Without that knowledge the only cell a peer can name is its own
// cluster id, the cell every cluster is until it is assigned to another; that
// is the authenticated PeerChannel identity, so naming it claims nothing the
// channel has not proven. A server with no cell authority refuses every cell.
func (s *FederationServer) peerOwnsCell(peerClusterID, cellID string) bool {
	log := s.logger.WithFields(logging.Fields{"peer_cluster": peerClusterID, "claimed_cell": cellID})
	// Our own identity is never something a peer tells us. PeerChannel already
	// refuses a caller claiming our cluster id; this is the same refusal for the
	// cell a frame names, in both of the namespaces that identify us.
	if cellID == s.clusterID || (s.controlCellID != "" && cellID == s.controlCellID) {
		log.Warn("Refusing a peer frame naming this Foghorn's own identity")
		return false
	}
	authority, ok := s.peerCellAuthority()
	if !ok {
		log.Error("Refusing a peer frame naming a cell: no peer control-cell authority is wired")
		return false
	}
	if known, ok := authority.PeerControlCell(peerClusterID); ok {
		if known != cellID {
			log.WithField("known_cell", known).Warn("Refusing a peer frame naming a control cell the peer does not belong to")
			return false
		}
		return true
	}
	if cellID != peerClusterID {
		log.Warn("Refusing a peer frame naming another cell for a peer whose cell is unknown")
		return false
	}
	return true
}

// peerKnown fails closed: with no peer authority wired, no cluster is known.
func (s *FederationServer) peerKnown(peerClusterID string) bool {
	authority, ok := s.peerManager.(PeerKnownAuthority)
	if !ok || isNilDependency(authority) {
		return false
	}
	return authority.PeerKnown(peerClusterID)
}

func (s *FederationServer) peerCellAuthority() (PeerCellAuthority, bool) {
	authority, ok := s.peerManager.(PeerCellAuthority)
	if !ok || isNilDependency(authority) {
		return nil, false
	}
	return authority, true
}

// droppedAdvertisementNotice bounds how often one peer's dropped advertisements
// are reported.
const droppedAdvertisementNotice = time.Minute

// droppedAdLogCapacity bounds the throttle map against id rotation.
const droppedAdLogCapacity = 1024

func (s *FederationServer) reportDroppedAdvertisement(peerClusterID string) bool {
	now := time.Now()
	s.droppedAdMu.Lock()
	defer s.droppedAdMu.Unlock()
	if last, seen := s.droppedAdLog[peerClusterID]; seen && now.Sub(last) < droppedAdvertisementNotice {
		return false
	}
	if s.droppedAdLog == nil {
		s.droppedAdLog = make(map[string]time.Time)
	}
	// The key is a peer-supplied cluster id, so the map would otherwise grow with
	// every distinct id ever seen. Expiry alone does not bound it: nothing is
	// prunable inside the notice interval, which is exactly the window a caller
	// rotating ids would use. So expire first, then refuse to grow past a size no
	// real deployment reaches — a peer count in the thousands is already wrong.
	for peer, last := range s.droppedAdLog {
		if now.Sub(last) >= droppedAdvertisementNotice {
			delete(s.droppedAdLog, peer)
		}
	}
	if len(s.droppedAdLog) >= droppedAdLogCapacity {
		return false
	}
	s.droppedAdLog[peerClusterID] = now
	return true
}

// ListTenantArtifacts returns all artifact metadata for a tenant on this cluster.
func (s *FederationServer) ListTenantArtifacts(ctx context.Context, req *foghornfederationpb.ListTenantArtifactsRequest) (*foghornfederationpb.ListTenantArtifactsResponse, error) {
	if err := s.authorizeFederationUnary(ctx, "ListTenantArtifacts", req); err != nil {
		return nil, err
	}
	// Tenant inventory is governed by the same all-or-nothing federation gate as mutation RPCs.
	if s.federationMutationsDisabled() {
		s.logger.WithFields(logging.Fields{
			"tenant_id":          req.GetTenantId(),
			"requesting_cluster": req.GetRequestingCluster(),
		}).Warn("ListTenantArtifacts: federation surface is disabled")
		return nil, status.Error(codes.FailedPrecondition, "federation_mutations_disabled")
	}
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if s.db == nil {
		return nil, status.Error(codes.Internal, "database not available")
	}

	rows, err := foghorndb.New(s.db).ListFederatedTenantArtifacts(ctx, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to query artifacts: %v", err)
	}
	var artifacts []*foghornfederationpb.ArtifactMetadata
	for _, row := range rows {
		artifacts = append(artifacts, &foghornfederationpb.ArtifactMetadata{
			ArtifactHash: row.ArtifactHash, ArtifactType: row.ArtifactType,
			InternalName: row.InternalName, Format: row.Format, StorageLocation: row.StorageLocation,
			SyncStatus: row.SyncStatus, S3Url: row.S3Url, SizeBytes: uint64(row.SizeBytes),
			CreatedAt: row.CreatedAt, FrozenAt: row.FrozenAt, StreamInternalName: row.StreamInternalName,
		})
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":          tenantID,
		"requesting_cluster": req.GetRequestingCluster(),
		"artifact_count":     len(artifacts),
	}).Info("ListTenantArtifacts served")

	return &foghornfederationpb.ListTenantArtifactsResponse{Artifacts: artifacts}, nil
}

// MigrateArtifactMetadata fetches artifact records from a source cluster and inserts them locally.
func (s *FederationServer) MigrateArtifactMetadata(ctx context.Context, req *foghornfederationpb.MigrateArtifactMetadataRequest) (*foghornfederationpb.MigrateArtifactMetadataResponse, error) {
	if err := s.authorizeFederationUnary(ctx, "MigrateArtifactMetadata", req); err != nil {
		return nil, err
	}
	// Metadata migration is governed by the same all-or-nothing federation gate as the other inbound RPCs.
	if s.federationMutationsDisabled() {
		s.logger.WithFields(logging.Fields{
			"tenant_id":      req.GetTenantId(),
			"source_cluster": req.GetSourceClusterId(),
		}).Warn("MigrateArtifactMetadata: federation surface is disabled")
		return &foghornfederationpb.MigrateArtifactMetadataResponse{Error: "federation_mutations_disabled"}, nil
	}
	tenantID := req.GetTenantId()
	sourceClusterID := req.GetSourceClusterId()
	if tenantID == "" || sourceClusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and source_cluster_id required")
	}
	if s.db == nil {
		return nil, status.Error(codes.Internal, "database not available")
	}
	if s.fedClient == nil || isNilDependency(s.peerManager) {
		return nil, status.Error(codes.Internal, "federation client not available")
	}

	log := s.logger.WithFields(logging.Fields{
		"tenant_id":      tenantID,
		"source_cluster": sourceClusterID,
	})

	peerAddr := s.peerManager.GetPeerAddr(sourceClusterID)
	if peerAddr == "" {
		return &foghornfederationpb.MigrateArtifactMetadataResponse{Error: "source cluster address unknown"}, nil
	}

	listResp, err := s.fedClient.ListTenantArtifacts(ctx, sourceClusterID, peerAddr, &foghornfederationpb.ListTenantArtifactsRequest{
		TenantId:          tenantID,
		RequestingCluster: s.clusterID,
	})
	if err != nil {
		return &foghornfederationpb.MigrateArtifactMetadataResponse{Error: "failed to list artifacts from source: " + err.Error()}, nil //nolint:nilerr // error encoded in response message
	}

	var migrated, exists int32
	for _, a := range listResp.Artifacts {
		inserted, err := upsertMigratedArtifactMetadata(ctx, s.db, tenantID, sourceClusterID, a)
		if err != nil {
			log.WithError(err).WithField("artifact_hash", a.ArtifactHash).Warn("Failed to upsert migrated artifact")
			continue
		}
		if inserted {
			migrated++
		} else {
			exists++
		}
	}

	log.WithFields(logging.Fields{
		"migrated":       migrated,
		"already_exists": exists,
		"total_source":   len(listResp.Artifacts),
	}).Info("Artifact metadata migration complete")

	return &foghornfederationpb.MigrateArtifactMetadataResponse{
		MigratedCount: migrated,
		AlreadyExists: exists,
	}, nil
}

func upsertMigratedArtifactMetadata(ctx context.Context, db *sql.DB, tenantID, sourceClusterID string, a *foghornfederationpb.ArtifactMetadata) (bool, error) {
	queries := foghorndb.New(db)
	textValue := func(value string) sql.NullString { return sql.NullString{String: value, Valid: value != ""} }
	artifactType := artifacts.CanonicalByteKind(a.ArtifactType)
	inserted, err := queries.InsertMigratedArtifactMetadata(ctx, foghorndb.InsertMigratedArtifactMetadataParams{
		ArtifactHash: a.ArtifactHash, ArtifactType: artifactType, TenantID: tenantID,
		InternalName: textValue(a.InternalName), Format: textValue(a.Format),
		StorageLocation: textValue(a.StorageLocation), SyncStatus: textValue(a.SyncStatus),
		S3Url: textValue(a.S3Url), SizeBytes: sql.NullInt64{Int64: int64(a.SizeBytes), Valid: true},
		OriginClusterID: textValue(sourceClusterID), StreamInternalName: textValue(a.StreamInternalName),
	})
	if err != nil {
		return false, err
	}
	if inserted > 0 {
		return true, nil
	}

	err = queries.FillMigratedArtifactMetadata(ctx, foghorndb.FillMigratedArtifactMetadataParams{
		ArtifactHash: a.ArtifactHash, ArtifactType: artifactType, TenantID: tenantID,
		InternalName: a.InternalName, Format: a.Format, StorageLocation: a.StorageLocation,
		SyncStatus: a.SyncStatus, S3Url: a.S3Url, SizeBytes: int64(a.SizeBytes),
		OriginClusterID: sourceClusterID, StreamInternalName: a.StreamInternalName,
	})
	if err != nil {
		return false, err
	}

	return false, nil
}

// ForwardArtifactCommand handles a peer forwarding an artifact command it couldn't
// handle locally. Dispatches to the local handler based on the command field.
func (s *FederationServer) ForwardArtifactCommand(ctx context.Context, req *foghornfederationpb.ForwardArtifactCommandRequest) (*foghornfederationpb.ForwardArtifactCommandResponse, error) {
	if err := s.authorizeFederationUnary(ctx, "ForwardArtifactCommand", req); err != nil {
		return nil, err
	}
	// Forwarded commands are governed by the same all-or-nothing federation gate as direct storage deletion.
	if s.federationMutationsDisabled() {
		s.logger.WithFields(logging.Fields{
			"command":       req.GetCommand(),
			"artifact_hash": req.GetArtifactHash(),
		}).Warn("ForwardArtifactCommand: federation surface is disabled")
		return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: false, Error: "federation_mutations_disabled"}, nil
	}
	if req.GetArtifactHash() == "" {
		return nil, status.Error(codes.InvalidArgument, "artifact_hash required")
	}
	if req.GetCommand() == "" {
		return nil, status.Error(codes.InvalidArgument, "command required")
	}
	if req.GetTenantId() == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if req.GetCommand() == RetireArtifactPointerCommand {
		return s.retireArtifactPointer(ctx, req.GetArtifactHash(), req.GetTenantId())
	}
	if req.GetCommand() == ReplacedArtifactVersionCommand {
		return s.dropReplacedArtifactVersion(ctx, req)
	}
	if err := s.revalidateForwardedArtifact(ctx, req); err != nil {
		if status.Code(err) == codes.NotFound {
			return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: false}, nil
		}
		if status.Code(err) == codes.FailedPrecondition {
			return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: false, Error: err.Error()}, nil
		}
		return nil, err
	}
	if s.artifactHandler == nil {
		return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: false, Error: "artifact handler not available"}, nil
	}

	log := s.logger.WithFields(logging.Fields{
		"command":       req.GetCommand(),
		"artifact_hash": req.GetArtifactHash(),
		"tenant_id":     req.GetTenantId(),
	})

	// Suppress re-forwarding: this request already came from a peer
	ctx = context.WithValue(ctx, ctxkeys.KeyNoForward, true)

	switch req.GetCommand() {
	case "delete_clip":
		resp, err := s.artifactHandler.DeleteClip(ctx, &sharedpb.DeleteClipRequest{
			ClipHash:          req.GetArtifactHash(),
			TenantId:          req.GetTenantId(),
			RequestedByUserId: req.GetRequestedByUserId(),
		})
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: false}, nil
			}
			return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: false, Error: err.Error()}, nil
		}
		log.Info("Forwarded delete_clip handled locally")
		return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: resp.GetSuccess()}, nil

	case "stop_dvr":
		stopReq := &sharedpb.StopDVRRequest{
			DvrHash:  req.GetArtifactHash(),
			TenantId: req.GetTenantId(),
		}
		if req.GetStreamId() != "" {
			streamID := req.GetStreamId()
			stopReq.StreamId = &streamID
		}
		resp, err := s.artifactHandler.StopDVR(ctx, stopReq)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: false}, nil
			}
			return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: false, Error: err.Error()}, nil
		}
		log.Info("Forwarded stop_dvr handled locally")
		return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: resp.GetSuccess()}, nil

	case "delete_dvr":
		resp, err := s.artifactHandler.DeleteDVR(ctx, &sharedpb.DeleteDVRRequest{
			DvrHash:           req.GetArtifactHash(),
			TenantId:          req.GetTenantId(),
			RequestedByUserId: req.GetRequestedByUserId(),
		})
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: false}, nil
			}
			return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: false, Error: err.Error()}, nil
		}
		log.Info("Forwarded delete_dvr handled locally")
		return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: resp.GetSuccess()}, nil

	case "delete_vod":
		resp, err := s.artifactHandler.DeleteVodAsset(ctx, &sharedpb.DeleteVodAssetRequest{
			ArtifactHash:      req.GetArtifactHash(),
			TenantId:          req.GetTenantId(),
			RequestedByUserId: req.GetRequestedByUserId(),
		})
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: false}, nil
			}
			return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: false, Error: err.Error()}, nil
		}
		log.Info("Forwarded delete_vod handled locally")
		return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: resp.GetSuccess()}, nil

	default:
		return &foghornfederationpb.ForwardArtifactCommandResponse{
			Handled: false,
			Error:   "unknown command: " + req.GetCommand(),
		}, nil
	}
}

// RetireArtifactPointerCommand is the ForwardArtifactCommand an origin cell sends
// its peers once it has committed an artifact's deletion.
const RetireArtifactPointerCommand = "retire_artifact_pointer"

// retireArtifactPointer retires this cell's adopted pointer to an artifact its
// origin cell deleted, so playback here stops routing to it at once instead of
// when the signed tombstone arrives. The command names no authority of its own:
// the pointer is retired only when its recorded origin cell, asked directly,
// answers that it holds no such artifact. Handled reports a retired pointer. A
// server that cannot read pointers or ask the origin returns an error rather
// than an empty answer, which the origin would read as no pointer here.
func (s *FederationServer) retireArtifactPointer(ctx context.Context, artifactHash, tenantID string) (*foghornfederationpb.ForwardArtifactCommandResponse, error) {
	if s.db == nil || isNilDependency(s.originPreparer) || isNilDependency(s.peerManager) {
		s.logger.WithFields(logging.Fields{"artifact_hash": artifactHash, "tenant_id": tenantID}).
			Error("Cannot retire a federated artifact pointer: pointer store or origin lookup is not wired")
		return nil, status.Error(codes.FailedPrecondition, "artifact pointer retirement is not available")
	}
	log := s.logger.WithFields(logging.Fields{"artifact_hash": artifactHash, "tenant_id": tenantID})
	queries := foghorndb.New(s.db)
	pointer, err := queries.GetLiveFederatedArtifactPointer(ctx, foghorndb.GetLiveFederatedArtifactPointerParams{
		ArtifactHash: artifactHash, TenantID: tenantID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return &foghornfederationpb.ForwardArtifactCommandResponse{}, nil
	}
	if err != nil {
		log.WithError(err).Error("Failed to read a federated artifact pointer to retire")
		return nil, status.Error(codes.Internal, "failed to read artifact pointer")
	}
	origin := pointer.OriginClusterID
	if origin == "" || origin == s.clusterID {
		return &foghornfederationpb.ForwardArtifactCommandResponse{}, nil
	}
	addr := s.peerManager.GetPeerAddr(origin)
	if addr == "" {
		return &foghornfederationpb.ForwardArtifactCommandResponse{Error: "origin cluster address unknown"}, nil
	}
	resp, err := s.originPreparer.PrepareArtifact(ctx, origin, addr, &foghornfederationpb.PrepareArtifactRequest{
		ArtifactId:        artifactHash,
		RequestingCluster: s.clusterID,
		ArtifactType:      pointer.ArtifactType,
		TenantId:          tenantID,
	})
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "origin cluster %s unreachable: %v", origin, err)
	}
	if resp.GetError() != control.PrepareArtifactNotFoundRefusal {
		return &foghornfederationpb.ForwardArtifactCommandResponse{}, nil
	}
	retired := false
	if err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txq := foghorndb.New(tx)
		n, txErr := txq.TombstoneFederatedArtifact(ctx, foghorndb.TombstoneFederatedArtifactParams{
			ArtifactHash: artifactHash, TenantID: tenantID,
		})
		if txErr != nil {
			return txErr
		}
		retired = n > 0
		_, txErr = txq.SettleFederatedArtifactCatalogRevision(ctx, foghorndb.SettleFederatedArtifactCatalogRevisionParams{
			ArtifactHash: artifactHash, TenantID: tenantID,
		})
		return txErr
	}); err != nil {
		log.WithError(err).Error("Failed to retire a federated pointer to a deleted artifact")
		return nil, status.Error(codes.Internal, "failed to retire artifact pointer")
	}
	if retired {
		log.WithField("origin_cluster_id", origin).Info("Retired the federated pointer to an artifact its origin deleted")
		// This cell's edges hold relay caches of the artifact that only this
		// cell can tell to go.
		control.SendArtifactDeleteToClusterNodes(ctx, control.NewTenantMediaHolders(), pointer.ArtifactType, artifactHash, tenantID, time.Time{}, nil)
	}
	return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: retired}, nil
}

// ReplacedArtifactVersionCommand is the ForwardArtifactCommand an origin cell
// sends its peers once it has replaced an artifact's media under the same hash
// (an operator repair or restore, or a chapter finalized again). It names the
// version the origin published and the sending cell.
const ReplacedArtifactVersionCommand = "replaced_artifact_version"

// dropReplacedVersionOnCellNodes keeps this cell's node copies of the previous
// version out of routing and tells this cell's nodes to drop what they hold of
// it, with the cell's drop ledger and its retells. complete is false while a
// node that may need the drop has no ledger row (the ledger could not be
// read, a node could not be judged); nodes told before are not told again.
var dropReplacedVersionOnCellNodes = func(ctx context.Context, hash, tenantID string, size uint64, objectVersion string) (map[string]error, bool) {
	return control.TellCellNodesOfReplacedVersion(ctx, hash, tenantID, "", size, objectVersion)
}

// senderSpeaksForOrigin reports whether a replaced-version command comes from
// the artifact's origin: the origin cluster itself, or the control cell that
// serves it. A Foghorn identifies as its own cell while the pointer names the
// media cluster the artifact was recorded in, so the two match through the
// peer records Quartermaster supplies, never through the sender's claim.
func (s *FederationServer) senderSpeaksForOrigin(sender, origin string) bool {
	if sender == "" {
		return false
	}
	if sender == origin {
		return true
	}
	authority, ok := s.peerCellAuthority()
	if !ok {
		return false
	}
	originCell, found := authority.PeerControlCell(origin)
	if !found || originCell == "" {
		return false
	}
	senderCell := sender
	if known, found := authority.PeerControlCell(sender); found {
		senderCell = known
	}
	return senderCell == originCell
}

// dropReplacedArtifactVersion has this cell's nodes drop the previous version
// of an artifact its origin cell replaced. This cell's edges relay the media
// from the origin's storage: a running stream input keeps the version it
// loaded until told, and only this cell knows its nodes. A node that restarts
// its input heals without the command: each relay resolve carries the
// origin's current size and object version.
//
// Only the origin can cause a drop. The command acts on this cell's own
// pointer to the tenant's artifact, and only when the sender is the origin
// that pointer records or the control cell that serves it. What is dropped is
// decided by the origin's answer to a direct PrepareArtifact, never by the
// command: a command whose version
// disagrees with that answer is stale or forged, and drops nothing. Telling a
// node the same version again is harmless, so the origin can retell freely.
// Handled reports that this cell's nodes were told; an empty answer without an
// error means there is nothing to do here, which settles the origin's notice.
// It is given only when this cell has no live pointer to the artifact or the
// origin says the artifact is gone; any other answer is an error, so the
// origin tells again.
func (s *FederationServer) dropReplacedArtifactVersion(ctx context.Context, req *foghornfederationpb.ForwardArtifactCommandRequest) (*foghornfederationpb.ForwardArtifactCommandResponse, error) {
	artifactHash, tenantID := req.GetArtifactHash(), req.GetTenantId()
	if s.db == nil || isNilDependency(s.originPreparer) || isNilDependency(s.peerManager) {
		s.logger.WithFields(logging.Fields{"artifact_hash": artifactHash, "tenant_id": tenantID}).
			Error("Cannot drop a replaced artifact version: pointer store or origin lookup is not wired")
		return nil, status.Error(codes.FailedPrecondition, "replaced version drop is not available")
	}
	log := s.logger.WithFields(logging.Fields{
		"artifact_hash": artifactHash, "tenant_id": tenantID, "sender_cluster_id": req.GetSenderClusterId(),
		"command_size_bytes": req.GetCurrentSizeBytes(), "command_object_version": req.GetCurrentObjectVersion(),
	})
	queries := foghorndb.New(s.db)
	pointer, err := queries.GetLiveFederatedArtifactPointer(ctx, foghorndb.GetLiveFederatedArtifactPointerParams{
		ArtifactHash: artifactHash, TenantID: tenantID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		// No pointer here, or the artifact was deleted: nothing relays it.
		return &foghornfederationpb.ForwardArtifactCommandResponse{}, nil
	}
	if err != nil {
		log.WithError(err).Error("Failed to read the federated pointer of a replaced artifact")
		return nil, status.Error(codes.Internal, "failed to read artifact pointer")
	}
	origin := pointer.OriginClusterID
	if origin == "" || origin == s.clusterID || (pointer.ArtifactType != "vod" && pointer.ArtifactType != "chapter") {
		return &foghornfederationpb.ForwardArtifactCommandResponse{}, nil
	}
	if !s.senderSpeaksForOrigin(req.GetSenderClusterId(), origin) {
		log.WithField("origin_cluster_id", origin).Warn("Refused a replaced-version command from a cell that is not the artifact's origin")
		return &foghornfederationpb.ForwardArtifactCommandResponse{Error: "sender is not the artifact's origin cell"}, nil
	}
	// Edges read both a VOD and a chapter through the relay's vod path, so
	// the version that counts is the one the origin answers for the vod file.
	current, gone, why := s.originCurrentVersion(ctx, origin, artifactHash, tenantID)
	if gone {
		// The origin deleted the artifact since: its delete retires the
		// pointer, and there is no version to keep.
		return &foghornfederationpb.ForwardArtifactCommandResponse{}, nil
	}
	if why != "" {
		// Not an answer the drop can rest on yet; the origin tells again.
		log.WithField("origin_cluster_id", origin).WithField("reason", why).
			Info("Replaced-version command waits for the origin's current version")
		return &foghornfederationpb.ForwardArtifactCommandResponse{Error: why}, nil
	}
	size, version := current.GetSizeBytes(), current.GetObjectVersion()
	if req.GetCurrentSizeBytes() != size || (req.GetCurrentObjectVersion() != "" && version != "" && req.GetCurrentObjectVersion() != version) {
		// Either a newer replace overtook this command, whose notice the
		// origin now holds instead (an answer to this one settles nothing
		// there), or the origin does not answer the replaced version yet.
		// Neither drops anything; the origin tells again.
		log.WithFields(logging.Fields{"origin_size_bytes": size, "origin_object_version": version}).
			Info("Replaced-version command disagrees with the origin's current version; dropping nothing")
		return &foghornfederationpb.ForwardArtifactCommandResponse{Error: "the origin answers another version"}, nil
	}
	if version == "" {
		version = req.GetCurrentObjectVersion()
	}
	if err := queries.SetFederatedPointerCurrentSize(ctx, foghorndb.SetFederatedPointerCurrentSizeParams{
		ArtifactHash: artifactHash, TenantID: tenantID, SizeBytes: int64(size), //nolint:gosec // artifact sizes fit int64
	}); err != nil {
		log.WithError(err).Error("Failed to record the origin's current size on the federated pointer")
		return nil, status.Error(codes.Internal, "failed to update artifact pointer")
	}
	failures, complete := dropReplacedVersionOnCellNodes(ctx, artifactHash, tenantID, size, version)
	for nodeID, sendErr := range failures {
		log.WithError(sendErr).WithField("target_node_id", nodeID).
			Warn("Could not tell a node to drop the previous version of an artifact its origin replaced")
	}
	if !complete {
		// A node here got no ledger row, so nothing in this cell tells it
		// again: the origin's next telling does.
		log.Warn("Not every node of this cell was told to drop the previous version; the origin tells again")
		return &foghornfederationpb.ForwardArtifactCommandResponse{Error: "this cell's nodes are not all told yet"}, nil
	}
	log.WithFields(logging.Fields{"origin_cluster_id": origin, "current_size_bytes": size, "current_object_version": version}).
		Info("Told this cell's nodes to drop the previous version of an artifact its origin replaced")
	return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: true}, nil
}

// originCurrentVersion asks the artifact's origin cell for the current
// version of its vod file. An origin whose storage is another cluster answers
// with a redirect that still names the size and version it published, and
// that answer decides: the storage cell holds only a pointer. gone reports
// that the origin says the artifact does not exist; otherwise why is non-empty
// when the answer names no current version to keep (not ready, not stored, a
// redirect without a version, a lookup or presign that failed, an unknown
// address), which is not final.
func (s *FederationServer) originCurrentVersion(ctx context.Context, origin, artifactHash, tenantID string) (resp *foghornfederationpb.PrepareArtifactResponse, gone bool, why string) {
	addr := s.peerManager.GetPeerAddr(origin)
	if addr == "" {
		return nil, false, "cluster " + origin + " address unknown"
	}
	resp, err := s.originPreparer.PrepareArtifact(ctx, origin, addr, &foghornfederationpb.PrepareArtifactRequest{
		ArtifactId: artifactHash, RequestingCluster: s.clusterID, ArtifactType: "vod", TenantId: tenantID,
	})
	if err != nil {
		return nil, false, "cluster " + origin + " unreachable: " + err.Error()
	}
	if redirect := strings.TrimSpace(resp.GetRedirectClusterId()); redirect != "" {
		if resp.GetSizeBytes() == 0 || resp.GetObjectVersion() == "" {
			return nil, false, "origin redirects to storage cluster " + redirect + " without naming the stored version"
		}
		return resp, false, ""
	}
	switch {
	case resp.GetError() == control.PrepareArtifactNotFoundRefusal:
		return nil, true, ""
	case resp.GetError() != "":
		return nil, false, "origin: " + resp.GetError()
	case !resp.GetReady() || resp.GetSizeBytes() == 0:
		return nil, false, "origin reports no stored current version yet"
	case resp.GetUrl() == "" && resp.GetPeerRelayUrl() == "":
		return nil, false, "origin returned neither a presigned URL nor a peer relay"
	}
	return resp, false, ""
}

func (s *FederationServer) revalidateForwardedArtifact(ctx context.Context, req *foghornfederationpb.ForwardArtifactCommandRequest) error {
	if s.db == nil {
		s.logger.WithFields(logging.Fields{
			"command":       req.GetCommand(),
			"artifact_hash": req.GetArtifactHash(),
			"tenant_id":     req.GetTenantId(),
		}).Warn("Skipping forwarded artifact revalidation because database is unavailable")
		return nil
	}

	artifactType, err := artifactTypeForForwardCommand(req.GetCommand())
	if err != nil {
		return err
	}

	dbStreamID, err := foghorndb.New(s.db).FederatedArtifactStreamID(ctx, foghorndb.FederatedArtifactStreamIDParams{
		ArtifactHash: req.GetArtifactHash(), ArtifactType: artifactType, TenantID: req.GetTenantId(),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return status.Error(codes.NotFound, "artifact not found")
	}
	if err != nil {
		return status.Error(codes.Internal, "failed to verify artifact ownership")
	}

	if req.GetCommand() == "stop_dvr" && req.GetStreamId() != "" && dbStreamID != "" && dbStreamID != req.GetStreamId() {
		return status.Error(codes.FailedPrecondition, "stream_id mismatch")
	}

	return nil
}

func artifactTypeForForwardCommand(command string) (string, error) {
	switch command {
	case "delete_clip":
		return "clip", nil
	case "stop_dvr", "delete_dvr":
		return "dvr", nil
	case "delete_vod":
		return "vod", nil
	default:
		return "", status.Error(codes.InvalidArgument, "unknown command: "+command)
	}
}

func requireFederationServiceAuth(ctx context.Context) error {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return status.Error(codes.PermissionDenied, "federation rpc requires service authentication")
	}
	return nil
}
