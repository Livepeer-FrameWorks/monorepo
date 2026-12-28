package grpc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithy "github.com/aws/smithy-go"

	"frameworks/api_balancing/internal/appconfig"
	"frameworks/api_balancing/internal/artifactoutbox"
	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/federation"
	"frameworks/api_balancing/internal/handlers"
	"frameworks/api_balancing/internal/identity"
	"frameworks/api_balancing/internal/jobs"
	localauthority "frameworks/api_balancing/internal/mediaauthority"
	"frameworks/api_balancing/internal/state"
	"frameworks/api_balancing/internal/storage"
	"frameworks/api_balancing/internal/tenanterasure"
	"frameworks/api_balancing/internal/triggers"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	purserclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clips"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/events"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/noderelay"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/vodupload"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/x402"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// S3ClientInterface defines the S3 operations needed by FoghornGRPCServer
type S3ClientInterface interface {
	CreateMultipartUpload(ctx context.Context, key string, contentType string) (string, error)
	GeneratePresignedUploadParts(key, uploadID string, partCount int, expiry time.Duration) ([]storage.UploadPart, error)
	CompleteMultipartUpload(ctx context.Context, key, uploadID string, parts []storage.CompletedPart) error
	AbortMultipartUpload(ctx context.Context, key, uploadID string) error
	// Exists reports whether the final object is present. Used by CompleteVodUpload to reconcile a
	// retry where the multipart already completed on a prior attempt (S3 returns NoSuchUpload).
	Exists(ctx context.Context, key string) (bool, error)
	// HeadObjectInfo reads the completed object's size so CompleteVodUpload can compare it with the
	// size the upload declared.
	HeadObjectInfo(ctx context.Context, key string) (bool, int64, string, error)
	ListUploadedParts(ctx context.Context, key, uploadID string) ([]storage.UploadedPart, error)
	BuildVodS3Key(tenantID, artifactHash, filename string) string
	BuildS3URL(key string) string
	Delete(ctx context.Context, key string) error
	PutObject(ctx context.Context, key string, body []byte, contentType string) error
	GeneratePresignedGET(key string, expiry time.Duration) (string, error)
}

// CacheInvalidator is implemented by the trigger processor to invalidate and lookup cached tenant data
type CacheInvalidator interface {
	InvalidateTenantCache(tenantID string) int
	InvalidatePlaybackAuthCache(tenantID string, internalNames []string) int
	GetBillingStatus(ctx context.Context, internalName, tenantID string) *triggers.BillingStatus
	GetClusterPeers(internalName, tenantID string) []*clusterpeerpb.TenantClusterPeer
}

type localIngestResolver interface {
	ResolveLocalIngestContext(context.Context, string) (*commodorepb.ResolveStreamContextResponse, bool, error)
}

type localPlaybackPolicyEvaluator interface {
	EvaluateLocalPlaybackPolicy(context.Context, string, string, *ipcpb.ViewerConnectTrigger) (string, bool)
	RefuseBlockedReferrer(context.Context, string, string, *ipcpb.ViewerConnectTrigger) bool
}

type federationRPC interface {
	QueryStream(ctx context.Context, peerClusterID, peerAddr string, req *foghornfederationpb.QueryStreamRequest) (*foghornfederationpb.QueryStreamResponse, error)
	NotifyOriginPull(ctx context.Context, peerClusterID, peerAddr string, req *foghornfederationpb.OriginPullNotification) (*foghornfederationpb.OriginPullAck, error)
	PrepareArtifact(ctx context.Context, peerClusterID, peerAddr string, req *foghornfederationpb.PrepareArtifactRequest) (*foghornfederationpb.PrepareArtifactResponse, error)
	ForwardArtifactCommand(ctx context.Context, peerClusterID, peerAddr string, req *foghornfederationpb.ForwardArtifactCommandRequest) (*foghornfederationpb.ForwardArtifactCommandResponse, error)
}

type peerAddrResolver interface {
	GetPeerAddr(clusterID string) string
	GetPeers() map[string]string
}

// FoghornGRPCServer implements the Foghorn control plane gRPC services
type FoghornGRPCServer struct {
	foghornpb.UnimplementedClipControlServiceServer
	foghornpb.UnimplementedDVRControlServiceServer
	foghornpb.UnimplementedViewerControlServiceServer
	foghornpb.UnimplementedVodControlServiceServer
	foghornpb.UnimplementedTenantControlServiceServer
	foghornpb.UnimplementedMediaAuthorityControlServiceServer
	foghornpb.UnimplementedMediaPlacementControlServiceServer
	foghornpb.UnimplementedNodeControlServiceServer
	sharedpb.UnimplementedArtifactCreationStatusServiceServer

	db               *sql.DB
	logger           logging.Logger
	lb               *balancer.LoadBalancer
	geoipReader      *geoip.Reader
	geoipCache       *cache.Cache
	decklogClient    *decklog.BatchedClient
	s3Client         S3ClientInterface
	cacheInvalidator CacheInvalidator
	purserClient     *purserclient.GRPCClient
	remoteEdgeCache  *federation.RemoteEdgeCache
	federationClient federationRPC
	peerManager      peerAddrResolver
	// replacedVersionPeerStore overrides the peer notice ledger in tests.
	replacedVersionPeerStore replacedVersionPeerStore
	storageResolver          storageResolverFactory
	clusterID                string
	instanceID               string
	redisStore               *state.RedisStateStore
	// playbackWebhookTests limits the access tester when there is no redisStore.
	playbackWebhookTests localPlaybackWebhookTests
	// inventoryPools and inventoryNodes report this replica's database pools and node inventory state for
	// DiagnoseInventory; a nil inventoryNodes reads the default state manager.
	inventoryPools          func() []state.DatabasePoolStats
	inventoryNodes          func() []state.NodeInventoryDiagnosis
	artifactCleaner         *artifacts.Cleaner
	tenantEraser            *tenanterasure.Eraser
	recordThumbnailCleanup  func(context.Context, *sql.Tx, string, string) error
	mediaAuthorityStore     *localauthority.Store
	cellPlacementCapability func(context.Context) (localauthority.CellPlacementCapability, error)
	signingKeyUse           triggers.SigningKeyUseRecorder
	localIngestResolver     localIngestResolver
	commodoreOutage         *federation.CentralOutageBackoff
	ownCommodoreOutage      federation.CentralOutageBackoff
	ingestPlacementPreparer control.IngestPlacementPreparer
	ingestPlacementRequired bool
	viewerPlacementPreparer control.ViewerPlacementPreparer
	viewerPlacementRequired bool
	storedMediaPlacement    control.ViewerPlacementPermitter
	// storedMediaPlacementRequired latches once the permitter is installed, so a
	// later clear refuses stored media instead of serving it unfiltered.
	storedMediaPlacementRequired bool
	localPlaybackPolicy          localPlaybackPolicyEvaluator
	capacityObserver             *balancer.PlacementCapacityObserver
	pushSourceObserver           *federation.PlacementPushSourceObserver
	// storageClusters and storageCellID let the records reclaim prove no other cell stores under this cell's bucket.
	storageClusters storageClusterLister
	storageCellID   string
}

// storageResolverFactory builds a per-request storage.ClusterResolver. The
// factory is injected so tests can supply a stub without wiring real S3
// config. Production wires it from cmd/foghorn/main.go to read the local
// STORAGE_S3_* config and consult Quartermaster for advertised backings.
type storageResolverFactory func(ctx context.Context, tenantID string) *storage.ClusterResolver

// SetMediaAuthorityStore enables durable application of signed, cell-bound
// tenant and media-object authority.
func (s *FoghornGRPCServer) SetMediaAuthorityStore(store *localauthority.Store) {
	s.mediaAuthorityStore = store
	s.cellPlacementCapability = nil
	if store != nil {
		s.cellPlacementCapability = store.CellPlacementCapability
	}
}

func (s *FoghornGRPCServer) SetSigningKeyUseRecorder(recorder triggers.SigningKeyUseRecorder) {
	s.signingKeyUse = recorder
}

func (s *FoghornGRPCServer) SetLocalIngestResolver(resolver localIngestResolver) {
	s.localIngestResolver = resolver
}

// SetCommodoreOutageBackoff shares the process-wide Commodore outage backoff
// that publisher admission runs behind; without one the server keeps its own.
func (s *FoghornGRPCServer) SetCommodoreOutageBackoff(backoff *federation.CentralOutageBackoff) {
	s.commodoreOutage = backoff
}

func (s *FoghornGRPCServer) commodoreBackoff() *federation.CentralOutageBackoff {
	if s.commodoreOutage != nil {
		return s.commodoreOutage
	}
	return &s.ownCommodoreOutage
}

// SetIngestPlacementPreparer installs the policy path before serving requests.
// Once required, a missing adapter is unavailable, never legacy selection.
func (s *FoghornGRPCServer) SetIngestPlacementPreparer(preparer control.IngestPlacementPreparer) {
	s.ingestPlacementPreparer = preparer
	s.ingestPlacementRequired = true
}

// SetViewerPlacementPreparer requires the shared prepared-destination path;
// clearing the adapter cannot restore legacy routing.
func (s *FoghornGRPCServer) SetViewerPlacementPreparer(preparer control.ViewerPlacementPreparer) {
	s.viewerPlacementPreparer = preparer
	s.viewerPlacementRequired = true
}

// SetStoredMediaPlacementPermitter installs serving-policy enforcement for
// artifact playback. Stored media keeps its storage ranking; this only removes
// destinations the tenant's policy refuses. Calling it requires placement from
// then on; clearing the permitter refuses stored media rather than restoring
// unfiltered storage candidates.
func (s *FoghornGRPCServer) SetStoredMediaPlacementPermitter(permitter control.ViewerPlacementPermitter) {
	s.storedMediaPlacementRequired = true
	s.storedMediaPlacement = permitter
}

func (s *FoghornGRPCServer) SetLocalPlaybackPolicyEvaluator(evaluator localPlaybackPolicyEvaluator) {
	s.localPlaybackPolicy = evaluator
}

// NewFoghornGRPCServer creates a new Foghorn gRPC server
func NewFoghornGRPCServer(
	db *sql.DB,
	logger logging.Logger,
	lb *balancer.LoadBalancer,
	geoReader *geoip.Reader,
	geoCache *cache.Cache,
	decklogClient *decklog.BatchedClient,
	s3Client S3ClientInterface,
	purserClient *purserclient.GRPCClient,
) *FoghornGRPCServer {
	return &FoghornGRPCServer{
		db:            db,
		logger:        logger,
		lb:            lb,
		geoipReader:   geoReader,
		geoipCache:    geoCache,
		decklogClient: decklogClient,
		s3Client:      s3Client,
		purserClient:  purserClient,
	}
}

// RegisterServices registers all Foghorn gRPC services with the server
func (s *FoghornGRPCServer) RegisterServices(grpcServer *grpc.Server) {
	foghornpb.RegisterClipControlServiceServer(grpcServer, s)
	foghornpb.RegisterDVRControlServiceServer(grpcServer, s)
	foghornpb.RegisterViewerControlServiceServer(grpcServer, s)
	foghornpb.RegisterVodControlServiceServer(grpcServer, s)
	foghornpb.RegisterTenantControlServiceServer(grpcServer, s)
	foghornpb.RegisterMediaAuthorityControlServiceServer(grpcServer, s)
	foghornpb.RegisterMediaPlacementControlServiceServer(grpcServer, s)
	foghornpb.RegisterNodeControlServiceServer(grpcServer, s)
	sharedpb.RegisterArtifactCreationStatusServiceServer(grpcServer, s)
	erasurepb.RegisterTenantErasureServiceServer(grpcServer, &erasureserver.Server{
		Stores:    []erasureserver.Store{{Database: "foghorn", Conn: s.db}},
		NotErased: &erasurepb.ErasureBlocker{Code: erasureserver.WaitingMedia, Detail: "recordings, clips, uploads and thumbnails are not erased"},
	})
}

// enrichClusterID returns the cluster for an operation. Prefers explicit
// cluster_id from the caller; otherwise resolves through the identity
// facade, which layers in-memory state (serving node's cluster) over the
// shared registry (origin cluster) — so an instance that never saw the
// ingest trigger flow still attributes correctly instead of returning "".
//
// Tenant-aware guard prevents cross-tenant stream name collisions from
// enriching artifacts with another tenant's cluster context.
func (s *FoghornGRPCServer) enrichClusterID(explicit, streamName, tenantID string) string {
	if explicit != "" {
		return explicit
	}
	resolver := identity.Default()
	if streamName == "" || resolver == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	id, err := resolver.ResolveStream(ctx, streamName)
	if err != nil {
		return ""
	}
	if tenantID != "" && id.TenantID != "" && id.TenantID != tenantID {
		return ""
	}
	if id.ServingCluster != "" {
		return id.ServingCluster
	}
	return id.OriginClusterID
}

// resolveDVROriginCluster resolves the SINGLE origin cluster reused for both the
// Commodore intent/business row (via RegisterDVR) and Foghorn's own artifact row,
// so the two planes never record different origins. The origin is the cluster
// that produces the recording: the storage node's cluster. Only nodes of the
// origin cluster may store the recording's chapters (authorizeStorageReplication),
// so an origin other than the recorder's cluster would leave every chapter
// unstorable. requested (the request's or the stream's cluster) applies only
// while the storage node's cluster is unknown, then this Foghorn's own cell.
// ok is false only when all three are empty — the caller then fails the create
// instead of persisting an unconvergeable intent.
func (s *FoghornGRPCServer) resolveDVROriginCluster(requested, storageNodeID string) (cluster string, ok bool) {
	if ns := state.DefaultManager().GetNodeState(storageNodeID); ns != nil && ns.ClusterID != "" {
		cluster = ns.ClusterID
	}
	if cluster == "" {
		cluster = requested
	}
	if cluster == "" {
		cluster = s.clusterID
	}
	return cluster, cluster != ""
}

// SetCacheInvalidator sets the cache invalidator for tenant cache management
func (s *FoghornGRPCServer) SetCacheInvalidator(ci CacheInvalidator) {
	s.cacheInvalidator = ci
}

// SetArtifactCleaner wires the shared cleanup helper used by DeleteClip,
// DeleteDVR, and DeleteVodAsset to delete S3 bytes (locally or via the
// federation delete delegate) after each delete has answered. Wired from
// cmd/foghorn/main.go; nil in tests that don't focus on cleanup, in which
// case the delete handlers soft-delete only and leave the bytes to the purge
// job.
func (s *FoghornGRPCServer) SetArtifactCleaner(c *artifacts.Cleaner) {
	s.artifactCleaner = c
}

// SetRemoteEdgeCache enables cross-cluster artifact lookups and origin-pull
// coordination. It no longer feeds viewer routing: cross-cell destinations come
// from the peer's placement service, not from cached peer telemetry.
func (s *FoghornGRPCServer) SetRemoteEdgeCache(cache *federation.RemoteEdgeCache, clusterID, instanceID string) {
	s.remoteEdgeCache = cache
	s.clusterID = clusterID
	s.instanceID = instanceID
}

// SetClusterID records this Foghorn's local cluster for storage placement.
func (s *FoghornGRPCServer) SetClusterID(clusterID string) {
	s.clusterID = clusterID
}

// SetRedisStateStore enables shared HA helpers that use Foghorn's cluster
// Redis state store but are owned by the gRPC server surface.
func (s *FoghornGRPCServer) SetRedisStateStore(store *state.RedisStateStore) {
	s.redisStore = store
}

// SetFederationClient enables cross-cluster QueryStream/NotifyOriginPull RPCs.
func (s *FoghornGRPCServer) SetFederationClient(fc *federation.FederationClient) {
	s.federationClient = fc
}

// SetStorageResolverFactory wires the per-request storage cluster resolver
// factory. Production wires this from cmd/foghorn/main.go with the local S3
// config + Quartermaster cluster_peers lookup; tests inject focused stubs.
func (s *FoghornGRPCServer) SetStorageResolverFactory(f storageResolverFactory) {
	s.storageResolver = f
}

// vodOriginStorage verifies that this Foghorn can store a VOD accepted for originClusterID. A VOD's durable
// storage belongs to the cluster that accepted it (Commodore routes the create to that cluster's Foghorn and
// records it as origin_cluster_id), so the origin must resolve to this cell's local backing. The multipart
// lifecycle is not federated, so an origin backed elsewhere is refused as a misroute rather than stored here.
func (s *FoghornGRPCServer) vodOriginStorage(ctx context.Context, tenantID, originClusterID string) error {
	origin := strings.TrimSpace(originClusterID)
	if origin == "" {
		return status.Error(codes.InvalidArgument, "cluster_id is required: a VOD is stored on the cluster that accepts it")
	}
	if s.storageResolver == nil {
		return status.Error(codes.FailedPrecondition, "storage service unavailable")
	}
	resolver := s.storageResolver(ctx, tenantID)
	if resolver == nil {
		return status.Error(codes.FailedPrecondition, "storage service unavailable")
	}
	cluster, mode := resolver.ResolveOriginDurable(origin)
	switch mode {
	case storage.StorageMintLocal:
		return nil
	case storage.StorageMintViaFederation:
		s.logger.WithFields(logging.Fields{"tenant_id": tenantID, "origin_cluster": origin, "storage_cluster": cluster}).
			Warn("Refusing VOD create: its origin cluster's storage is not this Foghorn's backend")
		return status.Errorf(codes.FailedPrecondition, "vod_origin_cluster_not_local: cluster %s is not stored by this Foghorn", origin)
	default:
		return status.Error(codes.FailedPrecondition, "storage service unavailable")
	}
}

// SetPeerManager enables peer address lookups for federation calls.
func (s *FoghornGRPCServer) SetPeerManager(pm *federation.PeerManager) {
	s.peerManager = pm
}

const artifactForwardPeerTimeout = 10 * time.Second

// forwardArtifactToFederation fans out a ForwardArtifactCommand to all known peers.
// Returns (handled, error). If any peer reports handled=true, stops immediately.
func (s *FoghornGRPCServer) forwardArtifactToFederation(ctx context.Context, command, artifactHash, tenantID, streamID string) (bool, error) {
	return s.forwardArtifactCommand(ctx, &foghornfederationpb.ForwardArtifactCommandRequest{
		Command:      command,
		ArtifactHash: artifactHash,
		TenantId:     tenantID,
		StreamId:     streamID,
	})
}

// forwardArtifactDeletionToFederation forwards a deletion with its requester,
// so the peer that owns the artifact attributes its artifact_deleted event.
func (s *FoghornGRPCServer) forwardArtifactDeletionToFederation(ctx context.Context, command, artifactHash, tenantID, requestedBy string) (bool, error) {
	return s.forwardArtifactCommand(ctx, &foghornfederationpb.ForwardArtifactCommandRequest{
		Command:           command,
		ArtifactHash:      artifactHash,
		TenantId:          tenantID,
		RequestedByUserId: requestedBy,
	})
}

// sendDeleteToRelayCacheNodes sends a committed clip or VOD deletion to every
// node that may hold the tenant's media other than the catalog holders, which
// already got it: those nodes can hold relay caches of the artifact that no inventory names. A node
// that failed or was offline gets it from the orphan cleanup job's fan-out
// pass.
func (s *FoghornGRPCServer) sendDeleteToRelayCacheNodes(ctx context.Context, tenantID, artifactType string, holders []string, hashes ...string) {
	mediaHolders := control.NewTenantMediaHolders()
	for _, hash := range hashes {
		for nodeID, err := range control.SendArtifactDeleteToClusterNodes(ctx, mediaHolders, artifactType, hash, tenantID, time.Time{}, holders) {
			s.logger.WithFields(logging.Fields{
				"artifact_hash": hash,
				"node_id":       nodeID,
				"error":         err,
			}).Debug("Failed to send artifact delete to a relay cache node")
		}
	}
}

// retirePeerArtifactPointers tells every peer cell that this cell committed the
// deletion of the given artifacts. A peer that adopted one as a federated pointer
// routes its playback from that pointer until the signed tombstone reaches it,
// which follows the catalog projection; each peer confirms the deletion with
// this cell and retires its pointer before the delete returns, so no cell keeps
// redirecting viewers to a deleted artifact. Peers are asked in parallel, each
// under the federation forward deadline (artifactForwardPeerTimeout), so a down or
// partitioned peer delays the delete by at most that deadline and never fails it:
// the deletion is committed before this runs. A peer that cannot be reached is
// logged with its error and converges when the signed tombstone reaches it.
func (s *FoghornGRPCServer) retirePeerArtifactPointers(ctx context.Context, tenantID string, artifactHashes ...string) {
	if s.federationClient == nil || s.peerManager == nil || tenantID == "" || len(artifactHashes) == 0 {
		return
	}
	peers := s.peerManager.GetPeers()
	var wg sync.WaitGroup
	for clusterID, addr := range peers {
		if clusterID == s.clusterID || addr == "" {
			continue
		}
		wg.Add(1)
		go func(clusterID, addr string) {
			defer wg.Done()
			peerCtx, cancel := context.WithTimeout(ctx, artifactForwardPeerTimeout)
			defer cancel()
			for _, hash := range artifactHashes {
				resp, err := s.federationClient.ForwardArtifactCommand(peerCtx, clusterID, addr, &foghornfederationpb.ForwardArtifactCommandRequest{
					Command:      federation.RetireArtifactPointerCommand,
					ArtifactHash: hash,
					TenantId:     tenantID,
				})
				fields := logging.Fields{"peer_cluster": clusterID, "artifact_hash": hash, "tenant_id": tenantID}
				switch {
				case err != nil:
					s.logger.WithError(err).WithFields(fields).Warn("Peer cell did not retire its pointer to a deleted artifact; its signed tombstone will")
				case resp.GetHandled():
					s.logger.WithFields(fields).Info("Peer cell retired its pointer to a deleted artifact")
				}
			}
		}(clusterID, addr)
	}
	wg.Wait()
}

// replacedVersionPeerStore is the part of foghorndb the peer notices use.
type replacedVersionPeerStore interface {
	RecordReplacedVersionPeerNotice(ctx context.Context, arg foghorndb.RecordReplacedVersionPeerNoticeParams) (int64, error)
	RetellReplacedVersionPeerNotice(ctx context.Context, arg foghorndb.RetellReplacedVersionPeerNoticeParams) (int64, error)
	RecordReplacedVersionPeerAnswer(ctx context.Context, arg foghorndb.RecordReplacedVersionPeerAnswerParams) (int64, error)
	ListReplacedVersionPeerNoticesToRetell(ctx context.Context, arg foghorndb.ListReplacedVersionPeerNoticesToRetellParams) ([]foghorndb.ListReplacedVersionPeerNoticesToRetellRow, error)
}

func (s *FoghornGRPCServer) replacedVersionPeers() replacedVersionPeerStore {
	if s.replacedVersionPeerStore != nil {
		return s.replacedVersionPeerStore
	}
	if s.db == nil {
		return nil
	}
	return foghorndb.New(s.db)
}

// replacedVersionPeerBackoff is the wait before a pending notice is sent
// again, per telling so far (at most ten).
const replacedVersionPeerBackoff = time.Minute

// replacedVersionNotice is one notice of a replaced version to one peer cell.
type replacedVersionNotice struct {
	peer, addr, tenantID, hash string
	size                       uint64
	objectVersion              string
}

// noticePeerSource lists the peer cells to tell and whether the cell's peer
// set is known; *federation.PeerManager implements it.
type noticePeerSource interface {
	NoticePeers() (map[string]string, bool)
}

// replacedVersionNoticePeers is the peer set a replaced-version notice goes to.
func (s *FoghornGRPCServer) replacedVersionNoticePeers() (map[string]string, bool) {
	if src, ok := s.peerManager.(noticePeerSource); ok {
		return src.NoticePeers()
	}
	return s.peerManager.GetPeers(), true
}

// TellPeersOfReplacedVersion tells every peer cell that this cell replaced an
// artifact's media under the same hash with the given version. Each peer
// confirms the version with this cell and has its own nodes drop the previous
// one: its edges relay the media from this cell's storage, and only the peer
// knows which of them run a stream of it. A notice per peer is recorded before
// it is sent and settled by the peer's answer; one the peer did not answer, or
// answered with an error (an older Foghorn answers an unknown command with
// InvalidArgument or Unimplemented), stays pending and RetellReplacedVersionPeers
// sends it again. Peers are asked in parallel, each under
// artifactForwardPeerTimeout. It reports whether the notices were recorded:
// false while the cell's peer set is not known yet or a notice could not be
// stored, so the caller's durable fan-out tries again.
func (s *FoghornGRPCServer) TellPeersOfReplacedVersion(ctx context.Context, tenantID, hash string, size uint64, objectVersion string) bool {
	if s.federationClient == nil || s.peerManager == nil {
		return true
	}
	if tenantID == "" || hash == "" || size == 0 {
		return true
	}
	peers, known := s.replacedVersionNoticePeers()
	if !known {
		s.logger.WithFields(logging.Fields{"artifact_hash": hash, "tenant_id": tenantID}).
			Warn("The cell's peer set is not known yet; the peer cells are told of the replaced version later")
		return false
	}
	var notices []replacedVersionNotice
	for clusterID, addr := range peers {
		if clusterID == s.clusterID || clusterID == "" {
			continue
		}
		notices = append(notices, replacedVersionNotice{peer: clusterID, addr: addr, tenantID: tenantID, hash: hash, size: size, objectVersion: objectVersion})
	}
	recorded := true
	store := s.replacedVersionPeers()
	toSend := notices
	if store != nil {
		toSend = notices[:0:0]
		for _, n := range notices {
			changed, err := store.RecordReplacedVersionPeerNotice(ctx, foghorndb.RecordReplacedVersionPeerNoticeParams{
				ArtifactHash: n.hash, PeerClusterID: n.peer, TenantID: n.tenantID,
				CurrentSizeBytes: int64(n.size), CurrentObjectVersion: n.objectVersion, //nolint:gosec // artifact sizes fit int64
			})
			if err != nil {
				recorded = false
				s.logger.WithError(err).WithFields(logging.Fields{"peer_cluster": n.peer, "artifact_hash": n.hash}).
					Warn("Could not record a replaced-version notice to a peer cell")
				continue
			}
			if changed == 0 {
				// A notice of this size that names the stored object is
				// recorded already; this one, naming none, would weaken it.
				continue
			}
			toSend = append(toSend, n)
		}
	}
	s.sendReplacedVersionNotices(ctx, toSend)
	return recorded
}

// RetellReplacedVersionPeers sends again the pending replaced-version notices
// whose backoff passed. Returns how many were sent.
func (s *FoghornGRPCServer) RetellReplacedVersionPeers(ctx context.Context) int {
	store := s.replacedVersionPeers()
	if store == nil || s.federationClient == nil || s.peerManager == nil {
		return 0
	}
	rows, err := store.ListReplacedVersionPeerNoticesToRetell(ctx, foghorndb.ListReplacedVersionPeerNoticesToRetellParams{
		BaseBackoffSeconds: int32(replacedVersionPeerBackoff / time.Second), RowLimit: 200,
	})
	if err != nil {
		s.logger.WithError(err).Warn("Could not list replaced-version notices to send peer cells again")
		return 0
	}
	notices := make([]replacedVersionNotice, 0, len(rows))
	for _, row := range rows {
		n := replacedVersionNotice{
			peer: row.PeerClusterID, addr: s.peerManager.GetPeerAddr(row.PeerClusterID), tenantID: row.TenantID, hash: row.ArtifactHash,
			size: uint64(row.CurrentSizeBytes), objectVersion: row.CurrentObjectVersion, //nolint:gosec // stored sizes are positive
		}
		if n.addr == "" {
			// This replica does not know where the peer is: it records
			// nothing, so the backoff of a replica that does is not moved.
			continue
		}
		claimed, err := store.RetellReplacedVersionPeerNotice(ctx, foghorndb.RetellReplacedVersionPeerNoticeParams{
			ArtifactHash: n.hash, PeerClusterID: n.peer,
			CurrentSizeBytes: row.CurrentSizeBytes, CurrentObjectVersion: n.objectVersion,
		})
		if err != nil {
			s.logger.WithError(err).WithFields(logging.Fields{"peer_cluster": n.peer, "artifact_hash": n.hash}).
				Warn("Could not record a retold replaced-version notice")
			continue
		}
		if claimed == 0 {
			// A newer notice, or the peer's answer, was recorded since the
			// listing: this one is no longer the one to send.
			continue
		}
		notices = append(notices, n)
	}
	s.sendReplacedVersionNotices(ctx, notices)
	return len(notices)
}

// sendReplacedVersionNotices sends each notice to its peer in parallel and
// records the answer: settled when the peer answered without an error,
// pending with the error otherwise.
func (s *FoghornGRPCServer) sendReplacedVersionNotices(ctx context.Context, notices []replacedVersionNotice) {
	store := s.replacedVersionPeers()
	var wg sync.WaitGroup
	for _, n := range notices {
		wg.Add(1)
		go func(n replacedVersionNotice) {
			defer wg.Done()
			fields := logging.Fields{"peer_cluster": n.peer, "artifact_hash": n.hash, "tenant_id": n.tenantID,
				"current_size_bytes": n.size, "current_object_version": n.objectVersion}
			lastError := ""
			if n.addr == "" {
				lastError = "peer address unknown"
			} else {
				peerCtx, cancel := context.WithTimeout(ctx, artifactForwardPeerTimeout)
				resp, err := s.federationClient.ForwardArtifactCommand(peerCtx, n.peer, n.addr, &foghornfederationpb.ForwardArtifactCommandRequest{
					Command:              federation.ReplacedArtifactVersionCommand,
					ArtifactHash:         n.hash,
					TenantId:             n.tenantID,
					CurrentSizeBytes:     n.size,
					CurrentObjectVersion: n.objectVersion,
					SenderClusterId:      s.clusterID,
				})
				cancel()
				switch {
				case err != nil:
					lastError = err.Error()
				case resp.GetError() != "":
					lastError = resp.GetError()
				case resp.GetHandled():
					s.logger.WithFields(fields).Info("Peer cell told its nodes to drop the previous version of a replaced artifact")
				}
			}
			if lastError != "" {
				s.logger.WithFields(fields).WithField("error", lastError).
					Warn("Peer cell did not act on a replaced artifact version; it is told again")
			}
			if store == nil {
				return
			}
			if _, err := store.RecordReplacedVersionPeerAnswer(ctx, foghorndb.RecordReplacedVersionPeerAnswerParams{
				ArtifactHash: n.hash, PeerClusterID: n.peer, LastError: truncateError(lastError),
				CurrentSizeBytes: int64(n.size), CurrentObjectVersion: n.objectVersion, //nolint:gosec // artifact sizes fit int64
			}); err != nil {
				s.logger.WithError(err).WithFields(fields).Warn("Could not record a peer cell's answer to a replaced-version notice")
			}
		}(n)
	}
	wg.Wait()
}

func truncateError(msg string) string {
	const maxError = 500
	if len(msg) > maxError {
		return msg[:maxError]
	}
	return msg
}

// A deleted artifact's objects are freed after its delete has answered, at most
// artifactByteDeleteConcurrency at a time per process and each within
// artifactByteDeleteTimeout. The delete is durable once its soft-delete
// commits, so a slow or unreachable object store neither delays nor fails it.
// A deletion that fails, times out or is cut short by a restart leaves the
// objects to the purge job, which frees the bytes of every deleted row before
// it drops the row.
const (
	artifactByteDeleteConcurrency = 8
	artifactByteDeleteTimeout     = 2 * time.Minute
)

var artifactByteDeleteSlots = make(chan struct{}, artifactByteDeleteConcurrency)

// deleteArtifactBytesAfterCommit frees ref's objects in the background, locally
// or through the federation delete delegate.
func (s *FoghornGRPCServer) deleteArtifactBytesAfterCommit(ref artifacts.ArtifactRef) {
	fields := logging.Fields{"artifact_hash": ref.Hash, "artifact_type": ref.Type}
	cleaner := s.artifactCleaner
	if cleaner == nil {
		s.logger.WithFields(fields).Warn("Artifact cleaner not wired; object deletion deferred to the purge job")
		return
	}
	go func() {
		artifactByteDeleteSlots <- struct{}{}
		defer func() { <-artifactByteDeleteSlots }()
		ctx, cancel := context.WithTimeout(context.Background(), artifactByteDeleteTimeout)
		defer cancel()
		err := cleaner.Delete(ctx, ref)
		switch {
		case errors.Is(err, artifacts.ErrMissingTarget):
			// No object key was ever recorded (an import whose source never
			// loaded, a VOD that never reached storage): nothing was stored,
			// and the purge job drops the row without a delete.
			s.logger.WithFields(fields).Debug("Deleted artifact has no stored objects to delete")
			return
		case err != nil:
			s.logger.WithError(err).WithFields(fields).Warn("Failed to delete a deleted artifact's objects; the purge job retries")
			return
		}
		s.logger.WithFields(fields).Debug("Deleted a deleted artifact's objects")
	}()
}

// deletionRequester is the user an artifact_deleted event is attributed to:
// the requester the calling service named on the request, or the caller's
// own user when it authenticated as one.
func deletionRequester(ctx context.Context, requestedBy string) string {
	if requestedBy != "" {
		return requestedBy
	}
	return ctxkeys.GetUserID(ctx)
}

// requestedByActor attributes a requested transition's domain event to the
// principal the calling service named on the request, with the token hash that
// service computed. Foghorn's artifact RPCs accept only service credentials,
// so a request that names no principal records an event without an actor.
func requestedByActor(named *commonpb.RequestActor) events.Option {
	actor, _ := events.ActorFromRequest(named)
	return events.WithActor(actor)
}

func (s *FoghornGRPCServer) forwardArtifactCommand(ctx context.Context, req *foghornfederationpb.ForwardArtifactCommandRequest) (bool, error) {
	command, artifactHash := req.GetCommand(), req.GetArtifactHash()
	if ctx.Value(ctxkeys.KeyNoForward) != nil {
		return false, nil
	}
	if req.GetTenantId() == "" {
		s.logger.WithFields(logging.Fields{
			"command":       command,
			"artifact_hash": artifactHash,
		}).Warn("Skipping federation forward for artifact command without tenant_id")
		return false, nil
	}
	if s.federationClient == nil || s.peerManager == nil {
		return false, nil
	}
	peers := s.peerManager.GetPeers()
	if len(peers) == 0 {
		return false, nil
	}

	clusterIDs := make([]string, 0, len(peers))
	for clusterID := range peers {
		clusterIDs = append(clusterIDs, clusterID)
	}
	sort.Strings(clusterIDs)

	for _, clusterID := range clusterIDs {
		addr := peers[clusterID]
		if clusterID == s.clusterID {
			continue
		}
		peerCtx, cancel := context.WithTimeout(ctx, artifactForwardPeerTimeout)
		resp, err := s.federationClient.ForwardArtifactCommand(peerCtx, clusterID, addr, req)
		cancel()
		if err != nil {
			s.logger.WithError(err).WithFields(logging.Fields{
				"peer_cluster":  clusterID,
				"command":       command,
				"artifact_hash": artifactHash,
			}).Debug("Federation forward failed for peer")
			continue
		}
		if resp.GetHandled() {
			s.logger.WithFields(logging.Fields{
				"peer_cluster":  clusterID,
				"command":       command,
				"artifact_hash": artifactHash,
			}).Info("Artifact command handled by federation peer")
			return true, nil
		}
	}
	return false, nil
}

// remoteArtifactAdapter wraps RemoteEdgeCache to satisfy control.RemoteArtifactLookup.
type remoteArtifactAdapter struct {
	cache *federation.RemoteEdgeCache
}

// remoteArtifactLookup returns a RemoteArtifactLookup backed by the cache, or nil.
func (s *FoghornGRPCServer) remoteArtifactLookup() control.RemoteArtifactLookup {
	if s.remoteEdgeCache == nil {
		return nil
	}
	return &remoteArtifactAdapter{cache: s.remoteEdgeCache}
}

func (a *remoteArtifactAdapter) GetRemoteArtifacts(ctx context.Context, artifactHash string) ([]*control.RemoteArtifactInfo, error) {
	entries, err := a.cache.GetRemoteArtifacts(ctx, artifactHash)
	if err != nil {
		return nil, err
	}
	infos := make([]*control.RemoteArtifactInfo, 0, len(entries))
	for _, e := range entries {
		infos = append(infos, &control.RemoteArtifactInfo{
			PeerCluster:  e.PeerCluster,
			NodeID:       e.NodeID,
			BaseURL:      e.BaseURL,
			SizeBytes:    e.SizeBytes,
			AccessCount:  e.AccessCount,
			LastAccessed: e.LastAccessed,
			GeoLat:       e.GeoLat,
			GeoLon:       e.GeoLon,
		})
	}
	return infos, nil
}

func (s *FoghornGRPCServer) emitDVRStartFailure(req *sharedpb.StartDVRRequest, reason string) {
	// No foghorn.artifacts row exists yet at the early-validation failures that call this
	// (source/storage resolution rejects before the DVR INSERT), so there is no state row to
	// couple the event to. Enqueue the FAILED event durably (own statement, not gated on
	// decklogClient, error not swallowed); the outbox worker delivers it to Decklog.
	dvrData := &ipcpb.DVRLifecycleData{
		Status: ipcpb.DVRLifecycleData_STATUS_FAILED,
		Error:  &reason,
		StreamInternalName: func() *string {
			if req.InternalName != "" {
				return &req.InternalName
			}
			return nil
		}(),
		StreamId: func() *string {
			if req.StreamId != nil && *req.StreamId != "" {
				return req.StreamId
			}
			return nil
		}(),
		TenantId: func() *string {
			if req.TenantId != "" {
				return &req.TenantId
			}
			return nil
		}(),
		UserId: func() *string {
			if req.UserId != nil && *req.UserId != "" {
				return req.UserId
			}
			return nil
		}(),
	}
	if err := artifactoutbox.EnqueueDVRLifecycle(dvrData); err != nil {
		s.logger.WithError(err).WithField("internal_name", req.InternalName).Error("Failed to enqueue DVR start-failure lifecycle event")
	}
}

// resolveEffectiveDVRConfig clamps the caller-requested DVR window through
// pkg/dvrpolicy. Inputs come from the caller (StartDVRRequest carries the
// tier policy bundle and any caller-supplied window); cluster overrides
// come from the local Foghorn process env (one Foghorn per cluster).
//
// The live DVR window is INDEPENDENT of retention. Retention is post-end-
// only and computed at FinalizeDVR from the snapshotted dvr_retention_days
// column; it does not clamp the rolling Mist window.
func (s *FoghornGRPCServer) resolveEffectiveDVRConfig(req *sharedpb.StartDVRRequest) dvrpolicy.Effective {
	tier := dvrpolicy.Tier{}
	if p := req.GetDvrPolicy(); p != nil {
		tier.DefaultWindowSeconds = int(p.GetDefaultWindowSeconds())
		tier.MaxWindowSeconds = int(p.GetMaxWindowSeconds())
		tier.DefaultSegmentDurationSeconds = int(p.GetDefaultSegmentDurationSeconds())
		tier.MaxEntries = int(p.GetMaxEntries())
		tier.AllowClusterExtension = p.GetAllowClusterExtension()
	}
	cluster := dvrpolicy.Cluster{}
	if cfg := s.dvrClusterPolicy(); cfg != nil {
		cluster = *cfg
	}
	requested := int(req.GetDvrWindowSeconds())
	effective := dvrpolicy.Resolve(
		dvrpolicy.Request{DVRWindowSeconds: requested},
		tier,
		cluster,
	)
	// Surface clamps so operators can see tier/cluster ceilings biting in
	// production. Two distinct cases worth flagging: caller asked for more
	// than they got (request clamped) and tier asked for more than the
	// cluster allows (cluster cap biting).
	if requested > 0 && requested > effective.DVRWindowSeconds {
		s.logger.WithFields(logging.Fields{
			"tenant_id":           req.GetTenantId(),
			"requested_seconds":   requested,
			"effective_seconds":   effective.DVRWindowSeconds,
			"tier_max_seconds":    tier.MaxWindowSeconds,
			"cluster_max_seconds": cluster.MaxWindowSeconds,
		}).Info("DVR window clamped below caller request")
	}
	if effective.UsedDefaultFallback {
		s.logger.WithFields(logging.Fields{
			"tenant_id":         req.GetTenantId(),
			"effective_seconds": effective.DVRWindowSeconds,
		}).Warn("DVR policy missing tier defaults; using platform fallback window")
	}
	return effective
}

// streamSourceForTenant selects a stream's source among the nodes the tenant's
// media may run on. A variable so tests need no Quartermaster entitlement.
var streamSourceForTenant = control.GetStreamSourceForTenant

func waitForStreamSource(ctx context.Context, tenantID, internalName string, timeout time.Duration) (nodeID string, baseURL string, ok bool) {
	if nodeID, baseURL, ok = streamSourceForTenant(tenantID, internalName); ok {
		return nodeID, baseURL, true
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			return "", "", false
		case <-ticker.C:
			if nodeID, baseURL, ok = streamSourceForTenant(tenantID, internalName); ok {
				return nodeID, baseURL, true
			}
		}
	}
}

func waitForStreamSourceWithHint(ctx context.Context, tenantID, internalName, sourceNodeHint string, timeout time.Duration) (nodeID string, baseURL string, ok bool) {
	if nodeID, baseURL, ok = sourceNodeFromHint(sourceNodeHint); ok {
		return nodeID, baseURL, true
	}
	return waitForStreamSource(ctx, tenantID, internalName, timeout)
}

func sourceNodeFromHint(sourceNodeHint string) (nodeID string, baseURL string, ok bool) {
	sourceNodeHint = strings.TrimSpace(sourceNodeHint)
	if sourceNodeHint == "" {
		return "", "", false
	}
	ns := state.DefaultManager().GetNodeState(sourceNodeHint)
	if ns == nil || !ns.IsHealthy || ns.LastHeartbeat.IsZero() || time.Since(ns.LastHeartbeat) > 2*time.Minute {
		return "", "", false
	}
	return sourceNodeHint, ns.BaseURL, true
}

// dvrRetentionDays returns the post-end retention days to snapshot onto
// foghorn.artifacts.dvr_retention_days at DVR start; FinalizeDVR reads that
// snapshot and never re-resolves it. 0 means the recording gets no expiry.
//
// registered is the retention Commodore resolved for the recording's stream
// when it was registered, and always wins. Without it the start request's
// policy bounds the recording: it holds the plan's cap, or the resolved value
// of a start Commodore sent. known is false when neither names a retention;
// the recording then gets no expiry, since nothing shows that it may be deleted.
func dvrRetentionDays(registered *int32, policy *sharedpb.DVRPolicy) (days int32, known bool) {
	switch {
	case registered != nil:
		return *registered, true
	case policy != nil && policy.RecordingRetentionDays != nil:
		return *policy.RecordingRetentionDays, true
	}
	return 0, false
}

// resolveArtifactInitialRetention computes the retention_until column for
// a new artifact insert (clip / VOD). When commodoreDays is non-nil, the
// upstream Commodore call has already run the full cascade (per-asset →
// per-stream → per-class tenant → system default → tier cap); we trust it.
// Otherwise the customer's choice is unknown and only the tier cap may set an
// expiry: a default would delete media the customer may have chosen to keep.
//
// Returned NullTime: Valid=false means write NULL retention_until (artifact
// never auto-expires).
func resolveArtifactInitialRetention(ctx context.Context, purser *purserclient.GRPCClient, tenantID string, commodoreDays *int32, logger logging.Logger) sql.NullTime {
	var days int32
	switch {
	case commodoreDays != nil:
		days = *commodoreDays
	case purser != nil && tenantID != "":
		bs, err := purser.GetTenantBillingStatus(ctx, tenantID)
		if err != nil {
			logger.WithError(err).WithField("tenant_id", tenantID).Warn("Artifact retention unknown and the plan cap could not be read; storing the artifact without an expiry")
		}
		days = bs.GetRecordingRetentionDays()
	}
	if days <= 0 {
		return sql.NullTime{}
	}
	return sql.NullTime{Valid: true, Time: time.Now().UTC().Add(time.Duration(days) * 24 * time.Hour)}
}

// dvrClusterPolicy returns the per-cluster DVR ceiling, if configured.
// Operator surface: gitops env file sets DVR_CLUSTER_MAX_WINDOW_SECONDS
// and DVR_CLUSTER_MAX_ENTRIES per cluster. Both default to 0 (no cluster
// override; tier ceilings stand). When set, dvrpolicy.Resolve clamps every
// resolved window through the cluster cap.
//
// Enterprise tenants whose tier flag AllowClusterExtension=true may have
// their max window raised by the cluster setting (up to platform_max=72h);
// non-enterprise tenants ignore the cluster window extension and only feel
// the cluster cap as a ceiling, not a floor.
func (s *FoghornGRPCServer) dvrClusterPolicy() *dvrpolicy.Cluster {
	settings := appconfig.Current()
	maxWindow := settings.DVRClusterMaxWindowSeconds
	maxEntries := settings.DVRClusterMaxEntries
	if maxWindow <= 0 && maxEntries <= 0 {
		return nil
	}
	return &dvrpolicy.Cluster{
		MaxWindowSeconds: maxWindow,
		MaxEntries:       maxEntries,
	}
}

// emitRoutingEvent submits a routing decision to the shared bounded queue.
func (s *FoghornGRPCServer) emitRoutingEvent(
	primary *sharedpb.ViewerEndpoint,
	viewerLat, viewerLon, nodeLat, nodeLon float64,
	internalName, streamTenantID, streamID, artifactHash, originClusterID string,
	durationMs float32,
	candidatesCount int32,
	eventType, source string,
) {
	if s.decklogClient == nil || primary == nil {
		return
	}

	selectedNode := primary.BaseUrl
	if selectedNode == "" {
		selectedNode = primary.Url
	}

	handlers.EnqueueRoutingEvent(s.decklogClient, &handlers.RoutingEvent{
		Status:            "success",
		Details:           "grpc_resolve",
		Score:             uint64(primary.LoadScore),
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

// CLIP CONTROL SERVICE IMPLEMENTATION

// buildClipLifecycleData creates an enriched ClipLifecycleData with timing fields
// CRITICAL: This function fixes the missing enrichment bug documented in ipc.proto lines 575-580
func buildClipLifecycleData(stage ipcpb.ClipLifecycleData_Stage, req *sharedpb.CreateClipRequest, reqID, clipHash string) *ipcpb.ClipLifecycleData {
	data := &ipcpb.ClipLifecycleData{
		Stage:     stage,
		RequestId: &reqID,
	}
	if clipHash != "" {
		data.ClipHash = clipHash
	}
	if req.TenantId != "" {
		data.TenantId = &req.TenantId
	}
	if req.StreamInternalName != "" {
		data.StreamInternalName = &req.StreamInternalName
	}
	if req.StreamId != nil && *req.StreamId != "" {
		data.StreamId = req.StreamId
	}
	// CRITICAL: Enrich with timing fields for analytics
	if req.StartUnix != nil {
		data.StartUnix = req.StartUnix
	}
	if req.StopUnix != nil {
		data.StopUnix = req.StopUnix
	}
	if req.StartMs != nil {
		data.StartMs = req.StartMs
	}
	if req.StopMs != nil {
		data.StopMs = req.StopMs
	}
	if req.DurationSec != nil {
		data.DurationSec = req.DurationSec
	}
	// Include mode for analytics
	if req.Mode != sharedpb.ClipMode_CLIP_MODE_UNSPECIFIED {
		modeStr := req.Mode.String()
		data.ClipMode = &modeStr
	}
	if req.ExpiresAt != nil {
		data.ExpiresAt = req.ExpiresAt
	}
	if req.UserId != nil && *req.UserId != "" {
		data.UserId = req.UserId
	}
	return data
}

// addChapterClipSourceParams names the chapter a CHAPTER clip is cut from and
// the Unix ms of the chapter MKV's first media, recorded when it was finalized.
// Helmsman cuts the chapter by media position from that start. The MKV's own
// wall clock is not used: chapters finalized while Mist wrote the finalize time
// as the MKV's DateUTC are still served, and Mist places a unix-time cut of
// them outside the chapter.
func addChapterClipSourceParams(sourceParams map[string]string, dispatch clipSourceDecision) {
	if dispatch.chapterArtifactHash == "" {
		return
	}
	sourceParams["source_chapter_artifact_hash"] = dispatch.chapterArtifactHash
	if dispatch.chapterMediaStartMs > 0 {
		sourceParams["source_chapter_media_start_ms"] = strconv.FormatInt(dispatch.chapterMediaStartMs, 10)
	}
}

func clipProcessingSourceKind(kind ipcpb.ClipPullRequest_SourceKind) string {
	switch kind {
	case ipcpb.ClipPullRequest_SOURCE_KIND_LIVE:
		return "live"
	case ipcpb.ClipPullRequest_SOURCE_KIND_DVR_ROLLING:
		return "dvr_rolling"
	case ipcpb.ClipPullRequest_SOURCE_KIND_CHAPTER:
		return "chapter"
	default:
		return ""
	}
}

func clipProcessingPreferredNode(nodeID string) string {
	if nodeID == "" {
		return ""
	}
	node := state.DefaultManager().GetNodeState(nodeID)
	if node == nil || !node.CapProcessing || !node.IsHealthy {
		return ""
	}
	if !node.CanRunClass(mist.ProcessingClassVideoTranscode) {
		return ""
	}
	return nodeID
}

// clipProducerClusterAccessible is the tenant entitlement of a cluster (control.ClusterAccessibleForTenantContext);
// a seam for tests.
var clipProducerClusterAccessible = control.ClusterAccessibleForTenantContext

// clipProducer returns the node to produce the clip on and the clip's origin cluster. The processing router
// places a clip's job only on nodes of its origin cluster, and only those nodes may store it
// (authorizeStorageReplication), so the origin is the cluster of the node that produces it. The source node
// produces it when it can transcode it and its cluster may hold the tenant's media; the origin is then the
// source node's cluster. Otherwise a node of requested, the stream's cluster, produces it and reads the
// source from the source node. A source node whose cluster is not known keeps requested as the origin.
func clipProducer(ctx context.Context, sourceNodeID, tenantID, requested string) (preferredNodeID, origin string) {
	preferredNodeID = clipProcessingPreferredNode(sourceNodeID)
	if preferredNodeID == "" {
		return "", requested
	}
	node := state.DefaultManager().GetNodeState(preferredNodeID)
	cluster := ""
	if node != nil {
		cluster = strings.TrimSpace(node.ClusterID)
	}
	if cluster == "" || cluster == requested {
		return preferredNodeID, requested
	}
	if !clipProducerClusterAccessible(ctx, cluster, tenantID) {
		return "", requested
	}
	return preferredNodeID, cluster
}

// clipSourceStoresForTenant reports whether a storage-capable clip source node
// may also write the tenant's clip. It applies the same cluster entitlement the
// balancer's storage selection uses for KeyClusterScope. NodeState.TenantID is
// the tenant that enrolled the node, which for official edges is the platform
// tenant, so it says nothing about which tenants the node may store for.
func clipSourceStoresForTenant(ctx context.Context, sourceNode *state.NodeState, tenantID string) bool {
	return sourceNode != nil && control.ClusterAccessibleForTenantContext(ctx, sourceNode.ClusterID, tenantID)
}

// CreateClip creates a new clip from a stream. It records the attempt in Foghorn's command
// ledger — 'accepted' before any fallible precheck, then 'committed' atomically with the
// artifact row, or a deferred 'rejected' on any pre-commit exit — which Commodore's
// convergence sweep reads to terminalize the intent. See docs/architecture/creation-saga.md.
func (s *FoghornGRPCServer) CreateClip(ctx context.Context, req *sharedpb.CreateClipRequest) (resp *sharedpb.CreateClipResponse, err error) {
	var prog creationLedgerProgress
	defer func() {
		err = s.finalizeCreationCommand(req.GetRequestId(), req.GetTenantId(), "clip", req.GetClipHash(), &prog, err)
	}()
	resp, err = s.createClipImpl(ctx, req, &prog)
	return resp, err
}

// existingClipResult returns the idempotent CreateClip response for a clip artifact
// that already exists (a retry after a lost response). found is false when no such
// artifact exists. The fulfilled range is recovered from the durable processing job so
// the response matches the original create; a second pass must not create a second
// artifact/job/outbox event.
func (s *FoghornGRPCServer) existingClipResult(ctx context.Context, tenantID, clipHash, playbackID string) (resp *sharedpb.CreateClipResponse, found bool, err error) {
	if tenantID == "" || clipHash == "" {
		return nil, false, nil
	}
	existingStatus, idErr := foghorndb.New(s.db).GetExistingClipStatus(ctx, foghorndb.GetExistingClipStatusParams{
		ArtifactHash: clipHash, TenantID: tenantID,
	})
	if errors.Is(idErr, sql.ErrNoRows) {
		return nil, false, nil
	}
	if idErr != nil {
		return nil, false, status.Errorf(codes.Internal, "failed to check existing clip artifact: %v", idErr)
	}
	startMsEff, durationMsEff := s.clipFulfilledTimingMs(ctx, tenantID, clipHash)
	return &sharedpb.CreateClipResponse{
		Status:              existingStatus.String,
		ClipHash:            clipHash,
		PlaybackId:          playbackID,
		EffectiveStartMs:    startMsEff,
		EffectiveDurationMs: durationMsEff,
	}, true, nil
}

func (s *FoghornGRPCServer) createClipImpl(ctx context.Context, req *sharedpb.CreateClipRequest, prog *creationLedgerProgress) (*sharedpb.CreateClipResponse, error) {
	if req.StreamInternalName == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_internal_name is required")
	}
	if req.TenantId == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}
	if req.GetInternalName() == "" {
		return nil, status.Error(codes.InvalidArgument, "internal_name is required")
	}
	if strings.TrimSpace(req.GetProcessesJson()) == "" {
		return nil, status.Error(codes.FailedPrecondition, "clip processing profile unavailable")
	}
	// The durable creation ledger is keyed by (request_id, clip_hash). When request_id is set (an
	// intent-driven Commodore create) the caller-minted clip_hash MUST accompany it: otherwise 'accepted'
	// would be recorded under the empty hash while 'committed' keys on the hash Foghorn later generates, so
	// the commit CAS could never match and the artifact transaction would always roll back. Commodore always
	// sends both; enforce the contract so a caller that omits the hash fails fast rather than silently.
	if req.GetRequestId() != "" && strings.TrimSpace(req.GetClipHash()) == "" {
		return nil, status.Error(codes.InvalidArgument, "clip_hash is required when request_id is set")
	}

	// Record 'accepted' in the durable command ledger (keyed by request_id + clip_hash)
	// BEFORE any fallible precheck: a failure past this point is a still-'accepted' row the
	// deferred finalizer flips to 'rejected', never an absent row the sweep polls forever. A
	// failed durable write fails the RPC so the client re-drives. See
	// docs/architecture/creation-saga.md.
	acceptState, acceptErr := s.recordCreationCommandAcceptedDurable(ctx, req.GetRequestId(), req.GetTenantId(), "clip", req.GetClipHash(), prog)
	if acceptErr != nil {
		s.logger.WithError(acceptErr).WithField("clip_hash", req.GetClipHash()).Error("Failed to record accepted clip creation command")
		if errors.Is(acceptErr, errCreationCommandIdentityMismatch) {
			return nil, status.Error(codes.FailedPrecondition, "request_id already used for a different artifact")
		}
		return nil, status.Errorf(codes.Unavailable, "failed to record clip creation attempt: %v", acceptErr)
	}
	// A terminal retry must not resume the create's external work. 'rejected' is
	// definitive; 'committed' means the clip artifact is already durable, so short-circuit
	// to the idempotent existing-artifact result (keyed by the request-carried clip_hash)
	// without re-dispatching.
	switch acceptState {
	case creationCommandRejected:
		return nil, status.Error(codes.FailedPrecondition, "clip creation was terminally rejected")
	case creationCommandCommitted:
		resp, found, existErr := s.existingClipResult(ctx, req.GetTenantId(), req.GetClipHash(), req.GetPlaybackId())
		if existErr != nil {
			return nil, existErr
		}
		if !found {
			return nil, status.Error(codes.Internal, "committed clip command has no artifact row")
		}
		s.logger.WithField("clip_hash", req.GetClipHash()).Info("CreateClip retry of a committed create; returning existing result (idempotent)")
		return resp, nil
	}

	// Clip size is not known until export completes; reject only when the
	// tenant is already at cap. See checkStorageEntitlement docs.
	if err := s.checkStorageEntitlement(ctx, req.TenantId, 0); err != nil {
		return nil, err
	}

	format := "mkv"

	// Select the storage-capable node that will write the clip artifact. The
	// source node can differ; Helmsman then pulls from that source node's Mist
	// /view endpoint and writes locally. TENANT ISOLATION: scope selection to this
	// tenant so a tenant-operated storage node can never receive another tenant's
	// durable work (the balancer only applies the isolation when the scope is set).
	sctx := context.WithValue(ctx, ctxkeys.KeyCapability, "storage")
	if req.TenantId != "" {
		sctx = context.WithValue(sctx, ctxkeys.KeyClusterScope, req.TenantId)
	}
	storageHost, _, _, _, _, err := s.lb.GetBestNodeWithScore(sctx, "", 0, 0, map[string]int{}, "", false)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "no storage node available: %v", err)
	}
	storageNodeID := s.lb.GetNodeIDByHost(storageHost)
	if storageNodeID == "" {
		return nil, status.Error(codes.Unavailable, "storage node not connected")
	}

	// Generate request_id for correlation
	reqID := uuid.New().String()

	// Normalize the requested clip range to absolute Unix-ms across all
	// ClipModes. The dispatcher (pickClipSource) compares against the
	// live shm boundary, rolling DVR window, and chapter ranges in
	// absolute wall-clock — every mode has to land in that space
	// before dispatch. Hash/storage still use the start+duration shape
	// downstream.
	clipStartMsAbs, clipEndMsAbs, normErr := resolveClipAbsoluteRangeMs(req, req.StreamInternalName)
	if normErr != nil {
		return nil, status.Errorf(codes.InvalidArgument, "resolve clip range: %v", normErr)
	}
	startMs := clipStartMsAbs
	durationMs := clipEndMsAbs - clipStartMsAbs

	// Use provided clip_hash from Commodore if available, otherwise generate locally
	var clipHash string
	if req.GetClipHash() != "" {
		clipHash = req.GetClipHash()
	} else {
		// Generate a hash locally when Commodore does not provide one.
		var errHash error
		clipHash, errHash = clips.GenerateClipHash(req.StreamInternalName, startMs, durationMs)
		if errHash != nil {
			s.logger.WithError(errHash).Error("Failed to generate clip hash")
			return nil, status.Error(codes.Internal, "failed to generate clip hash")
		}
	}

	// Idempotency: a retry after a lost response (client retry, or Commodore
	// re-driving the same intent) carries the SAME Commodore-minted clip_hash,
	// which is the artifact PK. If a clip artifact already exists for this
	// identity, return the SAME fulfilled range instead of re-dispatching — a
	// second pass must not create a second artifact/job/outbox event. The
	// fulfilled range is recovered from the durable processing job so the
	// response matches the original.
	if req.GetTenantId() != "" {
		resp, found, existErr := s.existingClipResult(ctx, req.GetTenantId(), clipHash, req.GetPlaybackId())
		if existErr != nil {
			return nil, existErr
		}
		if found {
			// The artifact already exists (a retry after a lost response). Ensure this
			// attempt's command row is 'committed' before returning success, so a live
			// artifact is never left behind a forever-'accepted' command the sweep would
			// poll as in-flight.
			if ensErr := s.ensureCreationCommandCommitted(ctx, req.GetRequestId(), req.GetTenantId(), "clip", clipHash, prog); ensErr != nil {
				return nil, status.Errorf(codes.Unavailable, "failed to finalize clip creation command: %v", ensErr)
			}
			s.logger.WithField("clip_hash", clipHash).Info("CreateClip is a retry for an existing clip artifact; returning existing result (idempotent)")
			return resp, nil
		}
	}

	// Emit STAGE_REQUESTED event to Decklog (with enriched timing fields)
	// Cluster attribution must never end up NULL: thumbnail readiness,
	// freeze storage resolution, and Chandler URL construction all key off
	// it. Stream-state enrichment misses for bare mist_native sources, so
	// fall back to the dispatch target's cluster, then this Foghorn's own.
	clipCluster := s.enrichClusterID(req.GetClusterId(), req.StreamInternalName, req.GetTenantId())
	if clipCluster == "" {
		if ns := state.DefaultManager().GetNodeState(storageNodeID); ns != nil && ns.ClusterID != "" {
			clipCluster = ns.ClusterID
		}
	}
	if clipCluster == "" {
		clipCluster = s.clusterID
	}
	// STAGE_REQUESTED commits with the state change that settles this request: the artifact
	// insert below (with clip.requested), or the command-ledger rejection when dispatch refuses it.
	requestedData := buildClipLifecycleData(ipcpb.ClipLifecycleData_STAGE_REQUESTED, req, reqID, clipHash)
	if clipCluster != "" {
		requestedData.OriginClusterId = &clipCluster
		requestedData.ServingClusterId = &clipCluster
	}

	// Source dispatch first — coverage-aware best-effort selection of
	// LIVE / DVR_ROLLING / CHAPTER (see pickClipSource). Invalid ranges,
	// genuine assessment errors, and ranges that overlap no source all
	// reject HERE, before any foghorn.artifacts / artifact_nodes inserts,
	// so a rejected request never leaves an orphan clip row behind.
	// (requested_params for audit are stored by Commodore, not Foghorn.)
	clipEndMs := startMs + durationMs
	liveCov, dvrCov, chapCov, dispatchErr := s.computeClipCoverages(ctx, req.TenantId, req.StreamInternalName, startMs, clipEndMs)
	var dispatch clipSourceDecision
	if dispatchErr == nil {
		dispatch, dispatchErr = chooseClipSource(startMs, clipEndMs, liveCov, dvrCov, chapCov)
	}
	if dispatchErr != nil {
		// Dispatch rejected before any foghorn.artifacts row was written, so no clip exists and no
		// domain event is published; the caller gets the error synchronously. The analytics rows
		// commit with the command-ledger rejection.
		failedData := buildClipLifecycleData(ipcpb.ClipLifecycleData_STAGE_FAILED, req, reqID, clipHash)
		errMsg := fmt.Sprintf("clip source dispatch: %v", dispatchErr)
		failedData.Error = &errMsg
		if clipCluster != "" {
			failedData.OriginClusterId = &clipCluster
			failedData.ServingClusterId = &clipCluster
		}
		if rejErr := s.rejectClipCreation(ctx, req, clipHash, prog, requestedData, failedData); rejErr != nil {
			s.logger.WithError(rejErr).WithField("clip_hash", clipHash).Error("Failed to record clip dispatch rejection; the deferred finalizer rejects the command")
		}
		s.logger.WithFields(logging.Fields{
			"tenant_id":     req.GetTenantId(),
			"stream_id":     req.GetStreamId(),
			"internal_name": req.GetStreamInternalName(),
			"clip_hash":     clipHash,
			"start_ms":      startMs,
			"end_ms":        clipEndMs,
			"error":         dispatchErr,
		}).Warn("Rejected clip source dispatch")
		return nil, status.Errorf(codes.FailedPrecondition, "clip source dispatch: %v", dispatchErr)
	}
	// Live-style sources are harvested from their recording node when
	// that differs from the clip output node. Same-node pulls use the
	// local Mist configured beside Helmsman; remote pulls use the source
	// node's public /view surface.
	var sourceHost string
	var sourceNodeID string
	var ingestHost string
resolve:
	for {
		switch dispatch.kind {
		case ipcpb.ClipPullRequest_SOURCE_KIND_LIVE:
			// Derive from sctx (NOT ctx) so KeyClusterScope=req.TenantId carries through: the live source
			// selection must stay tenant-isolated, since a source that advertises storage can be adopted as the
			// durable destination below and a cross-tenant node must never be reachable through that path.
			ictx := context.WithValue(sctx, ctxkeys.KeyCapability, "ingest")
			host, _, _, _, _, ingestErr := s.lb.GetBestNodeWithScore(ictx, req.StreamInternalName, 0, 0, map[string]int{}, "", true)
			liveNodeID := ""
			if ingestErr == nil {
				liveNodeID = s.lb.GetNodeIDByHost(host)
			}
			if ingestErr != nil || liveNodeID == "" {
				// Live was the best coverage but its source node is
				// unroutable (no ingest node, or the host is not a
				// connected node). Drop the live candidate and re-rank
				// among the recorded sources rather than failing the clip.
				// A live-fully-covered request short-circuits recorded
				// assessment, so the DVR/chapter candidates may be empty —
				// assess them now that a recorded fallback is needed.
				liveCov = clipCoverage{kind: ipcpb.ClipPullRequest_SOURCE_KIND_LIVE}
				recordedDVR, recordedChap, recErr := s.computeRecordedCoverages(ctx, req.TenantId, req.StreamInternalName, startMs, clipEndMs)
				if recErr != nil {
					return nil, status.Errorf(codes.Unavailable, "live clip source unroutable and recorded source assessment failed: %v", recErr)
				}
				dvrCov, chapCov = recordedDVR, recordedChap
				fallback, reErr := chooseClipSource(startMs, clipEndMs, liveCov, dvrCov, chapCov)
				if reErr != nil {
					return nil, status.Errorf(codes.Unavailable, "live clip source unroutable and no recorded source covers the range: %v", ingestErr)
				}
				s.logger.WithError(ingestErr).WithFields(logging.Fields{
					"clip_hash":     clipHash,
					"internal_name": req.StreamInternalName,
					"fallback_kind": fallback.kind.String(),
				}).Warn("Live clip source unroutable; falling back to recorded source")
				dispatch = fallback
				ingestHost = ""
				continue resolve
			}
			ingestHost = host
			sourceHost = host
			sourceNodeID = liveNodeID
		case ipcpb.ClipPullRequest_SOURCE_KIND_DVR_ROLLING:
			dvrNodeID := dispatch.sourceNodeID
			var dvrHost string
			var hostErr error
			if dvrNodeID != "" {
				dvrHost, hostErr = s.lb.GetNodeByID(dvrNodeID)
			}
			if dvrNodeID == "" || hostErr != nil {
				// The winning DVR's recording node is not in current state
				// (absent/disconnected). Drop the DVR candidate and re-rank
				// among the remaining sources rather than failing the clip.
				dvrCov = clipCoverage{kind: ipcpb.ClipPullRequest_SOURCE_KIND_DVR_ROLLING}
				fallback, reErr := chooseClipSource(startMs, clipEndMs, liveCov, dvrCov, chapCov)
				if reErr != nil {
					return nil, status.Errorf(codes.Unavailable, "active DVR recording node unavailable and no other source covers the range: %v", hostErr)
				}
				s.logger.WithError(hostErr).WithFields(logging.Fields{
					"clip_hash":     clipHash,
					"internal_name": req.StreamInternalName,
					"dvr_node_id":   dvrNodeID,
					"fallback_kind": fallback.kind.String(),
				}).Warn("DVR recording node unroutable; falling back to another source")
				dispatch = fallback
				continue resolve
			}
			sourceNodeID = dvrNodeID
			sourceHost = dvrHost
		}
		break resolve
	}
	if sourceNodeID != "" {
		if sourceNode := state.DefaultManager().GetNodeState(sourceNodeID); sourceNode != nil && sourceNode.CapStorage {
			// Co-locate the clip write on the source node (avoids a cross-node pull) ONLY when that node is a
			// valid tenant-scoped storage destination — the same isolation the initial GetBestNodeWithScore(sctx)
			// applied. A storage-capable source node in a cluster the tenant is not entitled to must NOT silently
			// replace the authorized destination; fall back to the tenant-scoped storage node in that case.
			if clipSourceStoresForTenant(ctx, sourceNode, req.TenantId) {
				storageNodeID = sourceNodeID
				storageHost = sourceHost
			} else {
				s.logger.WithFields(logging.Fields{
					"clip_hash":       clipHash,
					"source_node_id":  sourceNodeID,
					"source_cluster":  sourceNode.ClusterID,
					"req_tenant":      req.TenantId,
					"storage_node_id": storageNodeID,
				}).Warn("Source node advertises storage but its cluster is not entitled to the tenant; keeping tenant-scoped storage destination")
			}
		}
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":              req.GetTenantId(),
		"stream_id":              req.GetStreamId(),
		"internal_name":          req.GetStreamInternalName(),
		"clip_hash":              clipHash,
		"start_ms":               startMs,
		"end_ms":                 clipEndMs,
		"source_kind":            dispatch.kind.String(),
		"source_stream":          dispatch.streamName,
		"source_node_id":         dispatch.sourceNodeID,
		"source_dvr_hash":        dispatch.dvrHash,
		"source_chapter_hash":    dispatch.chapterArtifactHash,
		"effective_start_ms":     dispatch.effectiveStartMs,
		"effective_end_ms":       dispatch.effectiveEndMs,
		"partial":                dispatch.partial,
		"coverage_ms":            dispatch.coverageMs,
		"reason":                 dispatch.reason,
		"requested_clip_mode":    req.GetMode().String(),
		"requested_duration_sec": req.GetDurationSec(),
	}).Info("Selected clip source dispatch")

	storagePath := clips.BuildClipStoragePath(req.StreamInternalName, clipHash, format)
	clipRetentionUntil := s.clipRetentionUntil(ctx, req)

	// Resolve the source stream name and base URL BEFORE creating any artifact row. The LIVE case
	// can fail (unroutable source); resolving it here means a rejected request never leaves an
	// orphan clip row behind. Range normalization, dispatch, and source-node selection above are
	// already pre-insert, so all failure paths that reject the request precede the artifact insert.
	sourceStreamName := dispatch.streamName
	sourceBaseURL := ""
	switch dispatch.kind {
	case ipcpb.ClipPullRequest_SOURCE_KIND_LIVE:
		var sourceErr error
		sourceStreamName, sourceErr = clipLiveSourceStreamName(ctx, req, sourceNodeID)
		if sourceErr != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "clip source route unavailable: %v", sourceErr)
		}
		if sourceHost != "" && sourceNodeID != "" && sourceNodeID != storageNodeID {
			sourceBaseURL = control.DeriveMistHTTPBase(sourceHost)
		}
	case ipcpb.ClipPullRequest_SOURCE_KIND_DVR_ROLLING:
		if sourceHost != "" && sourceNodeID != "" && sourceNodeID != storageNodeID {
			sourceBaseURL = control.DeriveMistHTTPBase(sourceHost)
		}
	}

	// The fulfilled range is already whole-second aligned by source selection
	// (chooseClipSource ranks and clamps on harvestable seconds, rejecting a
	// sub-second collapse before any artifact insert). source_start_unix /
	// source_stop_unix are exact divisions, and the same range is reported back
	// to Commodore as start_time/duration.
	startUnix := dispatch.effectiveStartMs / 1000
	stopUnix := dispatch.effectiveEndMs / 1000
	sourceKind := clipProcessingSourceKind(dispatch.kind)
	if sourceKind == "" {
		return nil, status.Errorf(codes.Internal, "unsupported clip source kind: %s", dispatch.kind.String())
	}
	preferredNodeID, producerCluster := clipProducer(ctx, sourceNodeID, req.TenantId, clipCluster)
	if producerCluster != clipCluster {
		clipCluster = producerCluster
		requestedData.OriginClusterId = &clipCluster
		requestedData.ServingClusterId = &clipCluster
	}
	if sourceHost != "" && sourceNodeID != "" && preferredNodeID != sourceNodeID {
		sourceBaseURL = control.DeriveMistHTTPBase(sourceHost)
	}
	sourceParams := map[string]string{
		"source_kind":        sourceKind,
		"source_stream_name": sourceStreamName,
		"source_format":      format,
		"source_start_unix":  strconv.FormatInt(startUnix, 10),
		"source_stop_unix":   strconv.FormatInt(stopUnix, 10),
		"output_stream_name": req.StreamInternalName,
	}
	if sourceNodeID != "" {
		// The node whose Mist serves the source read; the dispatcher binds the
		// processing-source credential to it.
		sourceParams["source_node_id"] = sourceNodeID
	}
	if sourceBaseURL != "" {
		sourceParams["source_base_url"] = sourceBaseURL
	}
	if dispatch.dvrHash != "" {
		sourceParams["source_dvr_hash"] = dispatch.dvrHash
	}
	addChapterClipSourceParams(sourceParams, dispatch)
	if dispatch.windowMs > 0 {
		sourceParams[mist.ClipSourceExpiresParam] = strconv.FormatInt((dispatch.effectiveStartMs+dispatch.windowMs)/1000, 10)
	}

	// Create the clip artifact (directly as 'queued'), insert its processing job, and emit the QUEUED
	// lifecycle event in ONE transaction (durable outbox). Every resolution/validation that can reject
	// the request ran above, before any row exists, so this commit is the artifact's first durable
	// state. Committing the artifact row, the processing job, and the QUEUED event together is atomic: a
	// clip is never durable without its processing job. InsertProcessingJobWithSourceParamsTx joins THIS
	// tx via pg_advisory_xact_lock (a transaction-scoped advisory lock, released on our commit/rollback),
	// so the per-artifact insert dedup holds while composing with the outer tx. The event carries the
	// tenant id (buildClipLifecycleData sets it from req.TenantId); the outbox rejects an empty-tenant
	// event, which would roll this tx back. If the job insert fails, the whole tx rolls back — no orphan
	// clip, no orphan job.
	queuedData := buildClipLifecycleData(ipcpb.ClipLifecycleData_STAGE_QUEUED, req, reqID, clipHash)
	if clipCluster != "" {
		queuedData.OriginClusterId = &clipCluster
		queuedData.ServingClusterId = &clipCluster
	}
	var jobID string
	if txErr := s.withArtifactLifecycleTx(ctx, func(tx *sql.Tx) error {
		if execErr := foghorndb.New(tx).InsertQueuedClipArtifact(ctx, foghorndb.InsertQueuedClipArtifactParams{
			ArtifactHash: clipHash, StreamInternalName: sql.NullString{String: req.StreamInternalName, Valid: true},
			InternalName: sql.NullString{String: req.GetInternalName(), Valid: true}, StreamID: req.GetStreamId(),
			TenantID: req.TenantId, UserID: req.GetUserId(), RequestID: sql.NullString{String: reqID, Valid: true},
			ManifestPath: sql.NullString{String: storagePath, Valid: true}, Format: sql.NullString{String: format, Valid: true},
			OriginClusterID: sql.NullString{String: clipCluster, Valid: true}, RetentionUntil: clipRetentionUntil,
		}); execErr != nil {
			return execErr
		}
		insertedJobID, jobErr := jobs.InsertProcessingJobWithSourceParamsTx(ctx, tx, req.TenantId, clipHash, "process", nil, req.GetProcessesJson(), "", sourceParams, preferredNodeID)
		if jobErr != nil {
			return jobErr
		}
		jobID = insertedJobID
		// Commit the command ledger in the SAME tx as the artifact row so the
		// 'committed' outcome (with the artifact's catalog_revision) is durable
		// together with the clip.
		if cmdErr := recordCreationCommandCommitted(ctx, tx, req.GetRequestId(), req.GetTenantId(), "clip", clipHash); cmdErr != nil {
			return cmdErr
		}
		requested := &publicv1.ClipRequested{
			Artifact:   artifactoutbox.ClipArtifact(clipHash, req.GetStreamId()),
			DurationMs: durationMs,
		}
		if reqErr := artifactoutbox.EnqueueClipTransitionTx(ctx, tx, requestedData, requested, requestedByActor(req.GetActor())); reqErr != nil {
			return reqErr
		}
		return artifactoutbox.EnqueueClipLifecycleTx(ctx, tx, queuedData)
	}); txErr != nil {
		s.logger.WithFields(logging.Fields{
			"clip_hash":     clipHash,
			"internal_name": req.StreamInternalName,
			"error":         txErr,
		}).Error("Failed to store clip artifact, processing job, and queued lifecycle event")
		return nil, status.Error(codes.Internal, "failed to store artifact")
	}
	// The artifact row and its 'committed' ledger row committed together; the deferred
	// finalizer must not now record a contradictory 'rejected'.
	prog.committed = true
	// The durable queue write committed; wake local dispatchers. The tx variant intentionally does not
	// notify (the row is not durable until commit), so this is the notify site.
	jobs.NotifyProcessingJobQueued()
	s.logger.WithFields(logging.Fields{
		"clip_hash":       clipHash,
		"job_id":          jobID,
		"preferred_node":  preferredNodeID,
		"source_kind":     sourceKind,
		"source_stream":   sourceStreamName,
		"source_base_url": sourceBaseURL,
	}).Info("Queued clip processing job")

	// The artifact was created as 'queued' and its STAGE_QUEUED lifecycle event was committed in the
	// same transaction above, so there is no separate (swallow-prone) enqueue here.

	// Mirror the durable phase onto the in-memory stream state. The artifact row, the outbox event,
	// and the RPC response all report 'queued'; publishing an older 'requested' here would let a
	// consumer observe a regressed lifecycle phase relative to what durably committed.
	state.DefaultManager().UpdateStreamInstanceInfo(req.StreamInternalName, sourceNodeID, map[string]any{
		"clip_status":     "queued",
		"clip_request_id": reqID,
		"clip_format":     format,
	})

	return &sharedpb.CreateClipResponse{
		Status:              "queued",
		IngestHost:          ingestHost,
		StorageHost:         storageHost,
		NodeId:              storageNodeID,
		RequestId:           reqID,
		ClipHash:            clipHash,
		PlaybackId:          req.GetPlaybackId(),
		EffectiveStartMs:    dispatch.effectiveStartMs,
		EffectiveDurationMs: dispatch.effectiveEndMs - dispatch.effectiveStartMs,
		Partial:             dispatch.partial,
	}, nil
}

// DeleteStreamThumbnails durably records a deleted live stream's thumbnail-cleanup obligation and ACKS. Commodore
// calls this on stream deletion: a live stream (asset_key = stream_id) has no artifact row, so the purge job
// never reaches it, and its FINAL active version is never superseded, so version-supersession GC never reclaims
// it — without this the pointer + objects would be stranded. Rather than sweep S3 synchronously (a one-shot that
// leaks on any transport/partial failure), this records ONE durable obligation row inside a guarded transaction:
// its existence is the tombstone that fences claim/publish/projection immediately, and StreamCleanupJob then
// sweeps the bytes (routed by the snapshotted destination clusters) and drops the
// control rows, retried from the durable row until confirmed gone. Idempotent: a re-delivered obligation is a
// no-op. Success=true means the obligation is durably recorded (the caller's delivery outbox may clear), NOT that
// the bytes are already gone.
func (s *FoghornGRPCServer) DeleteStreamThumbnails(ctx context.Context, req *sharedpb.DeleteStreamThumbnailsRequest) (*sharedpb.DeleteStreamThumbnailsResponse, error) {
	streamID := strings.TrimSpace(req.GetStreamId())
	tenantID := strings.TrimSpace(req.GetTenantId())
	if streamID == "" || tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id and tenant_id are required")
	}
	if dErr := control.RecordStreamCleanupObligation(ctx, control.GetDB(), tenantID, streamID); dErr != nil {
		// Not durably recorded → return an error (no false ack) so the caller's delivery outbox retries.
		return nil, status.Errorf(codes.Internal, "record stream cleanup obligation: %v", dErr)
	}
	// Best-effort cache eviction: evict the in-cell Chandler's cached thumbnail objects so a warm cache does not
	// keep serving bytes the cleanup sweep is removing. The durable tombstone (recorded above, which fences
	// re-publication) plus the prefix sweep are the authority; this only shrinks the cached-after-delete window, so
	// a failure here is not surfaced.
	control.PushChandlerThumbnailInvalidate(streamID, s.logger)
	return &sharedpb.DeleteStreamThumbnailsResponse{Success: true}, nil
}

// clipStatusTerminal reports a clip status after which no clip.ready or
// clip.failed follows.
func clipStatusTerminal(status string) bool {
	switch status {
	case "ready", "failed", "deleted", "expired", "aborted":
		return true
	}
	return false
}

// DeleteClip deletes a clip. A clip that was already deleted is not found.
func (s *FoghornGRPCServer) DeleteClip(ctx context.Context, req *sharedpb.DeleteClipRequest) (*sharedpb.DeleteClipResponse, error) {
	if req.ClipHash == "" {
		return nil, status.Error(codes.InvalidArgument, "clip_hash is required")
	}
	// NOTE: tenant_id validation now happens at Commodore level

	// Check current status from foghorn.artifacts
	clipRow, err := foghorndb.New(s.db).GetClipForDeletion(ctx, foghorndb.GetClipForDeletionParams{
		ArtifactHash: req.ClipHash, TenantID: req.GetTenantId(),
	})

	if errors.Is(err, sql.ErrNoRows) {
		handled, forwardErr := s.forwardArtifactDeletionToFederation(ctx, "delete_clip", req.ClipHash, req.GetTenantId(), deletionRequester(ctx, req.GetRequestedByUserId()))
		if forwardErr != nil {
			return nil, status.Error(codes.Internal, "failed to forward clip deletion")
		}
		if handled {
			return &sharedpb.DeleteClipResponse{Success: true, Message: "clip deleted via federation"}, nil
		}
		return nil, status.Error(codes.NotFound, "clip not found")
	} else if err != nil {
		return nil, status.Error(codes.Internal, "failed to check clip existence")
	}

	if clipRow.Status.String == "deleted" {
		return nil, status.Error(codes.NotFound, "clip not found")
	}

	// Get node_id from artifact_nodes
	nodeID, nodeErr := foghorndb.New(s.db).LatestArtifactNodeID(ctx, req.ClipHash)
	if nodeErr != nil && !errors.Is(nodeErr, sql.ErrNoRows) {
		return nil, status.Error(codes.Internal, "failed to resolve clip node")
	}

	// DURABLE STATE FIRST: soft-delete the clip and record the DELETED lifecycle event in ONE
	// transaction (durable outbox, tenant-scoped) BEFORE removing any bytes. A byte-first delete
	// could leave a playable catalog row pointing at bytes that are already gone if the DB/outbox
	// tx then fails. Commodore enrichment is a network call, so build the event OUTSIDE the
	// transaction; the cleanup error is unknown here (cleanup runs after commit) and is reported
	// only in the RPC message. The outbox worker — not decklogClient — owns Decklog delivery.
	clipData := s.buildClipDeletedLifecycleData(ctx, req.ClipHash, nodeID, clipRow.SizeBytes, clipRow.RetentionUntil, clipRow.StreamInternalName, sql.NullString{String: clipRow.TenantID, Valid: true}, clipRow.UserID, "")
	transitioned := false
	if err = s.withArtifactLifecycleTx(ctx, func(tx *sql.Tx) error {
		transitioned = false
		recordThumbnailCleanup := s.recordThumbnailCleanup
		if recordThumbnailCleanup == nil {
			recordThumbnailCleanup = control.RecordStreamCleanupObligationTx
		}
		if cleanupErr := recordThumbnailCleanup(ctx, tx, clipRow.TenantID, req.ClipHash); cleanupErr != nil {
			return fmt.Errorf("record clip thumbnail cleanup: %w", cleanupErr)
		}
		affected, execErr := foghorndb.New(tx).DeleteClipCatalog(ctx, foghorndb.DeleteClipCatalogParams{
			ArtifactHash: req.ClipHash, TenantID: req.GetTenantId(),
		})
		if execErr != nil {
			return execErr
		}
		if affected == 0 {
			// Already deleted (or gone) at UPDATE time — do not enqueue a second DELETED event.
			return nil
		}
		transitioned = true
		if enqErr := artifactoutbox.EnqueueClipLifecycleTx(ctx, tx, clipData); enqErr != nil {
			return enqErr
		}
		// A clip deleted before it finished, directly or with its stream,
		// never becomes ready; clip.failed ends what clip.requested began.
		if !clipStatusTerminal(clipRow.Status.String) {
			failed := &publicv1.ClipFailed{
				Artifact: artifactoutbox.ClipArtifact(req.ClipHash, clipData.GetStreamId()),
				Reason:   publicv1.MediaFailureReason_MEDIA_FAILURE_REASON_SOURCE_UNAVAILABLE,
			}
			if enqErr := artifactoutbox.EnqueueArtifactFactTx(ctx, tx, clipRow.TenantID, failed); enqErr != nil {
				return enqErr
			}
		}
		return artifactoutbox.EnqueueArtifactDeletedTx(ctx, tx, clipRow.TenantID, deletionRequester(ctx, req.GetRequestedByUserId()),
			ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP, req.ClipHash, clipData.GetStreamId())
	}); err != nil {
		s.logger.WithError(err).Error("Failed to delete clip")
		return nil, status.Error(codes.Internal, "failed to delete clip")
	}

	// Lost a concurrent delete race (row already 'deleted' when the guarded UPDATE ran): report
	// already-deleted and do NO physical cleanup — the winning delete owns the bytes. Returning here
	// prevents duplicate DELETED analytics and byte removal for a delete this call did not commit.
	if !transitioned {
		return nil, status.Error(codes.NotFound, "clip not found")
	}

	// The catalog drops this clip's playback IDs only when the artifact
	// reconciler projects the deletion; kick it now rather than leave the
	// deleted artifact listed until the next unrelated pass.
	control.NotifyCatalogDirty()
	s.retirePeerArtifactPointers(ctx, clipRow.TenantID, req.ClipHash)

	// Terminate any not-yet-finished processing job so a deleted clip never processes (e.g. delete
	// races a freshly-queued job, or registry-write compensation). Best-effort and OUTSIDE the
	// delete transaction: the dispatcher also skips deleted artifacts, so a failure here only risks
	// a queued row lingering, not the clip re-processing.
	if jobErr := foghorndb.New(s.db).CancelClipProcessingJobs(ctx, sql.NullString{String: req.ClipHash, Valid: true}); jobErr != nil {
		s.logger.WithError(jobErr).WithField("clip_hash", req.ClipHash).Warn("Failed to cancel processing jobs for deleted clip")
	}

	// Physical cleanup runs only after the soft-delete and its thumbnail
	// obligation committed. A failed node command leaves a durable catalog
	// deletion that the node cleanup path can retry.
	cleanupError := ""

	// Send delete request to Helmsman if we know the storage node
	if nodeID != "" {
		requestID := uuid.NewString()
		deleteReq := &ipcpb.ClipDeleteRequest{
			ClipHash:  req.ClipHash,
			RequestId: requestID,
		}
		if errSend := control.SendClipDelete(nodeID, deleteReq); errSend != nil {
			if cleanupError != "" {
				cleanupError += "; "
			}
			cleanupError += fmt.Sprintf("node cleanup pending: %v", errSend)
			// Log but don't fail - the soft delete already committed, cleanup can happen later
			s.logger.WithFields(logging.Fields{
				"clip_hash": req.ClipHash,
				"node_id":   nodeID,
				"error":     errSend,
			}).Warn("Failed to send clip delete to storage node, will be cleaned up later")
		} else {
			s.logger.WithFields(logging.Fields{
				"clip_hash":  req.ClipHash,
				"node_id":    nodeID,
				"request_id": requestID,
			}).Info("Sent clip delete request to storage node")
		}
	}
	s.sendDeleteToRelayCacheNodes(ctx, req.TenantId, "clip", []string{nodeID}, req.ClipHash)

	s.deleteArtifactBytesAfterCommit(artifacts.ArtifactRef{
		Hash:                req.ClipHash,
		Type:                "clip",
		TenantID:            req.GetTenantId(),
		StreamInternal:      clipRow.StreamInternalName.String,
		Format:              clipRow.Format.String,
		StorageClusterID:    clipRow.StorageClusterID.String,
		OriginClusterID:     clipRow.OriginClusterID.String,
		ActiveObjectKey:     clipRow.ActiveObjectKey.String,
		ActiveDtshKey:       clipRow.ActiveDtshKey.String,
		PendingObjectKey:    clipRow.SyncObjectKey.String,
		DurableBackendLocal: clipRow.DurableBackendLocal,
		BackendID:           clipRow.BackendID.String,
	})

	s.logger.WithField("clip_hash", req.ClipHash).Info("Clip soft-deleted successfully")

	message := "clip deleted successfully"
	if cleanupError != "" {
		message = "clip deleted (" + cleanupError + ")"
	}
	return &sharedpb.DeleteClipResponse{
		Success: true,
		Message: message,
	}, nil
}

// DVR CONTROL SERVICE IMPLEMENTATION

// errDVRStartRaced signals that the recording UPDATE matched zero rows: a concurrent terminal
// transition (stop/fail/finalize) moved the artifact out of the startable set between the storage
// node accepting the recording and this commit. The start did not durably apply.
var errDVRStartRaced = errors.New("dvr start raced a concurrent terminal transition")

// buildDVRStartedLifecycleData builds the STATUS_STARTED lifecycle event for a DVR. Shared by the
// primary start path and the retry-reconciliation path so both carry identical identity fields. The
// tenant id must be set — the outbox rejects an empty-tenant lifecycle event.
func buildDVRStartedLifecycleData(req *sharedpb.StartDVRRequest, dvrHash, dvrCluster, streamID string) *ipcpb.DVRLifecycleData {
	data := &ipcpb.DVRLifecycleData{
		Status:           ipcpb.DVRLifecycleData_STATUS_STARTED,
		DvrHash:          dvrHash,
		OriginClusterId:  &dvrCluster,
		ServingClusterId: &dvrCluster,
		StartedAt:        func() *int64 { t := time.Now().Unix(); return &t }(),
	}
	if streamID != "" {
		data.StreamId = &streamID
	} else if req.StreamId != nil && *req.StreamId != "" {
		data.StreamId = req.StreamId
	}
	if req.TenantId != "" {
		data.TenantId = &req.TenantId
	}
	if req.InternalName != "" {
		data.StreamInternalName = &req.InternalName
	}
	if req.UserId != nil && *req.UserId != "" {
		data.UserId = req.UserId
	}
	return data
}

// reconcileStartingDVR handles a retry that finds an existing DVR row still in 'starting' (a prior
// StartDVR persisted the command attempt and (attempted to) dispatch it, but never observed the
// node's confirmation). It returns an HONEST status string, never an optimistic promotion:
//
//   - 'recording': the node's first DVRProgress already promoted the row (positive confirmation) —
//     the recording is genuinely running, so the caller returns "already_started".
//   - 'requested'/'starting': still in flight, the node has not yet confirmed — the caller returns
//     "starting". We do NOT re-send the start command inline here; the authoritative recording
//     transition is driven exclusively by the node's progress report. A crash between the
//     'starting' persist and the node's first progress ack
//     leaves the row 'starting' with no progress arriving; that honest, non-terminal state is
//     reconciled by jobs.DVRStartingRecoveryJob, which reads the persisted dvr_start_dispatch
//     descriptor and idempotently re-dispatches SendDVRStart (the sidecar treats a repeat start for
//     the same hash+stream as an idempotent ack), or finalizes the row failed if it stays
//     unrecoverable — strictly safer than a false 'recording'.
//   - anything terminal ('completed'/'completed_partial'/'failed'/'deleted'): a concurrent
//     stop/finalize won — surface FailedPrecondition rather than a false already_started/started.
//
// The returned string is the wire Status the caller reports; the bool is whether that maps to an
// active recording (true) so the caller can choose already_started vs starting.
func (s *FoghornGRPCServer) reconcileStartingDVR(ctx context.Context, req *sharedpb.StartDVRRequest, dvrHash string) (string, error) {
	current, err := foghorndb.New(s.db).GetDVRStatus(ctx, foghorndb.GetDVRStatusParams{
		ArtifactHash: dvrHash, TenantID: req.TenantId,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", status.Error(codes.FailedPrecondition, "DVR start could not be reconciled; artifact no longer exists")
	} else if err != nil {
		s.logger.WithError(err).WithField("dvr_hash", dvrHash).Error("Failed to re-read DVR status during start reconciliation")
		return "", status.Error(codes.Internal, "failed to reconcile DVR start")
	}
	switch current.String {
	case "recording":
		return "already_started", nil
	case "requested", "starting":
		return "starting", nil
	default:
		return "", status.Errorf(codes.FailedPrecondition, "DVR start could not be reconciled; recording state is terminal (%s)", current.String)
	}
}

// StartDVR initiates DVR recording for a stream
func (s *FoghornGRPCServer) StartDVR(ctx context.Context, req *sharedpb.StartDVRRequest) (*sharedpb.StartDVRResponse, error) {
	return s.startDVR(ctx, req, "")
}

// StartDVRWithSourceHint starts DVR with the node that just accepted ingest.
// Auto-record calls this from PUSH_REWRITE before active-stream lifecycle
// state may have propagated through Redis/DB. Manual API starts intentionally
// use StartDVR so they still require observed live source state.
func (s *FoghornGRPCServer) StartDVRWithSourceHint(ctx context.Context, req *sharedpb.StartDVRRequest, sourceNodeID string) (*sharedpb.StartDVRResponse, error) {
	return s.startDVR(ctx, req, sourceNodeID)
}

// dvrRecordingSupersededSession reports whether an existing active DVR row belongs to
// a DIFFERENT ingest session than the one now starting — so the caller records fresh
// instead of adopting it. When both sides carry an ingest generation it compares those
// (a PRECISE session identity: tenant + node + connector PID), which correctly treats a
// same-node reconnect — new connector PID → new generation — as a new session. When a
// generation is missing (legacy row, or the PID was unavailable) it falls back to the
// node-only comparison. Conservative: a missing/unparseable descriptor returns false so
// a genuine same-session retry keeps the already_started/reconcile path.
func dvrRecordingSupersededSession(dispatch sql.NullString, liveSourceNodeID, liveIngestGeneration string) bool {
	if !dispatch.Valid || dispatch.String == "" {
		return false
	}
	var d jobs.DVRStartDispatch
	if err := json.Unmarshal([]byte(dispatch.String), &d); err != nil {
		return false
	}
	if liveIngestGeneration != "" && d.IngestGeneration != "" {
		return d.IngestGeneration != liveIngestGeneration
	}
	if liveSourceNodeID == "" {
		return false
	}
	return d.SourceNodeID != "" && d.SourceNodeID != liveSourceNodeID
}

// adoptResumedDVR rebinds the recording a previous, now ended, session left running on
// this source node to the starting session's generation, under the same (stream, source
// node) lock as a fresh start. It adopts nothing when the start has no generation, when
// the previous session's recording is already stopping or terminal, or when it runs for
// another source node; the caller then records fresh.
func (s *FoghornGRPCServer) adoptResumedDVR(ctx context.Context, req *sharedpb.StartDVRRequest, sourceNodeID string) (hash, recordingStatus string, adopted bool, err error) {
	err = s.withArtifactLifecycleTx(ctx, func(tx *sql.Tx) error {
		queries := foghorndb.New(tx)
		if lockErr := queries.AcquireDVRStartLock(ctx, control.DVRStartLockKey(req.InternalName, sourceNodeID)); lockErr != nil {
			return lockErr
		}
		row, adoptErr := queries.AdoptResumedDVR(ctx, foghorndb.AdoptResumedDVRParams{
			NewGeneration: req.GetIngestGeneration(), TenantID: req.TenantId,
			StreamInternalName: sql.NullString{String: req.InternalName, Valid: true}, SourceNodeID: sourceNodeID,
		})
		if errors.Is(adoptErr, sql.ErrNoRows) {
			return nil
		}
		if adoptErr != nil {
			return adoptErr
		}
		hash, recordingStatus, adopted = row.ArtifactHash, row.Status.String, true
		return nil
	})
	return hash, recordingStatus, adopted, err
}

// respondExistingActiveDVR returns the correct start response for an already-active
// DVR row for this stream: the honest reconciled in-flight state for a
// requested/starting row (never a false already_started-dead), or already_started
// for a confirmed recording. Shared by the up-front existing-active check and the
// concurrency-loser path so a duplicate start always resolves to the winner.
//
// Storage placement is read from the EXISTING recording's own durable descriptor,
// NOT the caller's freshly-selected storage — a concurrency loser (or a retry that
// re-ran placement) may have picked a different storage node than where the winner
// actually records, and StorageNodeId is forwarded to the API caller.
func (s *FoghornGRPCServer) respondExistingActiveDVR(ctx context.Context, req *sharedpb.StartDVRRequest, existingHash, existingStatus, ingestHost string) (*sharedpb.StartDVRResponse, error) {
	playbackID := ""
	if control.CommodoreClient != nil {
		if resp, errResolve := control.CommodoreClient.ResolveDVRHash(ctx, existingHash); errResolve == nil && resp.Found {
			playbackID = resp.PlaybackId
		}
	}
	// Resolve the EXISTING recording's own storage placement from its durable
	// descriptor. This read is the whole reason the function exists (to return the
	// WINNER's placement to a loser/retry), so it FAILS CLOSED — a DB error, a null
	// descriptor, or an undecodable one returns an error rather than an
	// apparently-valid response with empty storage. Tenant-scoped per the multi-tenant
	// query contract.
	storageHost, storageNodeID := "", ""
	dispatch, err := foghorndb.New(s.db).GetDVRStartDispatch(ctx, foghorndb.GetDVRStartDispatchParams{
		ArtifactHash: existingHash, TenantID: req.GetTenantId(),
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "resolve existing DVR placement: %v", err)
	}
	if dispatch == "" {
		return nil, status.Error(codes.Internal, "existing DVR has no start descriptor")
	}
	var d jobs.DVRStartDispatch
	if err := json.Unmarshal([]byte(dispatch), &d); err != nil {
		return nil, status.Errorf(codes.Internal, "decode existing DVR descriptor: %v", err)
	}
	// node_id is a required descriptor field: an empty one (e.g. a valid but empty
	// {} descriptor) would return a success with no storage placement, which the API
	// forwards to the caller. Fail closed instead.
	if d.NodeID == "" {
		return nil, status.Error(codes.Internal, "existing DVR descriptor has no storage node")
	}
	storageNodeID = d.NodeID
	storageHost = d.NodeBaseURL
	if d.State == jobs.DVRDispatchStateSourceHandoffPending {
		s.dispatchDVRSourceHandoff(ctx, req.GetTenantId(), existingHash, d)
		return &sharedpb.StartDVRResponse{Status: "starting", DvrHash: existingHash, IngestHost: ingestHost,
			StorageHost: storageHost, StorageNodeId: storageNodeID, PlaybackId: playbackID}, nil
	}
	if existingStatus == "starting" || existingStatus == "requested" {
		reconciledStatus, recErr := s.reconcileStartingDVR(ctx, req, existingHash)
		if recErr != nil {
			return nil, recErr
		}
		return &sharedpb.StartDVRResponse{
			Status:        reconciledStatus,
			DvrHash:       existingHash,
			IngestHost:    ingestHost,
			StorageHost:   storageHost,
			StorageNodeId: storageNodeID,
			PlaybackId:    playbackID,
		}, nil
	}
	return &sharedpb.StartDVRResponse{
		Status:        "already_started",
		DvrHash:       existingHash,
		IngestHost:    ingestHost,
		StorageHost:   storageHost,
		StorageNodeId: storageNodeID,
		PlaybackId:    playbackID,
	}, nil
}

func (s *FoghornGRPCServer) startDVR(ctx context.Context, req *sharedpb.StartDVRRequest, sourceNodeHint string) (resp *sharedpb.StartDVRResponse, retErr error) {
	if req.InternalName == "" {
		return nil, status.Error(codes.InvalidArgument, "internal_name is required")
	}
	if req.TenantId == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	// DVR length is unknown at start time; reject only when the tenant is
	// already at cap. Active recordings finish on their own (no mid-session
	// kill). See checkStorageEntitlement docs.
	if err := s.checkStorageEntitlement(ctx, req.TenantId, 0); err != nil {
		s.emitDVRStartFailure(req, err.Error())
		return nil, err
	}

	// Resolve effective DVR live-window / segment / max-entries policy. The
	// caller (Commodore manual path; Foghorn auto-record) supplies the tier
	// policy bundle; pkg/dvrpolicy clamps it through tier_max + cluster_max
	// + platform_max. Applied only at start time — Mist split cannot change
	// mid-push, so tier upgrades affect the next session, not this one.
	//
	// Retention is intentionally NOT factored in: live window and retention
	// are independent concepts. retention_until lands on the artifact at
	// FinalizeDVR (ended_at + dvr_retention_days*24h, read from the
	// snapshot column we set below).
	effective := s.resolveEffectiveDVRConfig(req)

	// Resolve actual source node for this stream. In HA mode the Foghorn
	// receiving StartDVR may not be the Foghorn that handled the latest
	// Helmsman trigger; shared Redis state usually catches up immediately,
	// but manual DVR starts can race the stream lifecycle write. Wait
	// briefly so the command can still route through the HA control relay
	// once we know the node ID.
	sourceNodeID, baseURL, ok := waitForStreamSourceWithHint(ctx, req.TenantId, req.InternalName, sourceNodeHint, 6*time.Second)
	if !ok {
		s.logger.WithFields(logging.Fields{
			"tenant_id":         req.TenantId,
			"internal_name":     req.InternalName,
			"source_candidates": control.DescribeStreamSourceCandidates(req.TenantId, req.InternalName),
		}).Warn("DVR start found no source node")
		s.emitDVRStartFailure(req, "no source node available")
		return nil, status.Error(codes.Unavailable, "no source node available")
	}

	// Select storage node. TENANT ISOLATION: scope to this tenant so a tenant-operated storage node can never
	// receive another tenant's durable recording (the balancer applies the isolation only when the scope is set).
	sctx := context.WithValue(ctx, ctxkeys.KeyCapability, "storage")
	if req.TenantId != "" {
		sctx = context.WithValue(sctx, ctxkeys.KeyClusterScope, req.TenantId)
	}
	// The recording is stored in the cluster the request or the stream names when one of its storage nodes
	// may read the source; another cluster's node records it otherwise, and its cluster becomes the origin.
	requestedCluster := s.enrichClusterID(req.GetClusterId(), req.InternalName, req.GetTenantId())
	storageHost, storageNodeID, err := s.selectDVRStorageNode(sctx, req, sourceNodeID, requestedCluster)
	if err != nil {
		s.emitDVRStartFailure(req, fmt.Sprintf("no storage node available: %v", err))
		return nil, status.Errorf(codes.Unavailable, "no storage node available: %v", err)
	}
	if storageNodeID == "" {
		s.emitDVRStartFailure(req, "storage node not connected")
		return nil, status.Error(codes.Unavailable, "storage node not connected")
	}

	// Resolve the origin cluster ONCE; both the Commodore intent (RegisterDVR below)
	// and Foghorn's artifact row use this exact value so the two planes never diverge.
	dvrCluster, clusterOK := s.resolveDVROriginCluster(requestedCluster, storageNodeID)
	if !clusterOK {
		s.emitDVRStartFailure(req, "unable to resolve DVR origin cluster")
		return nil, status.Error(codes.FailedPrecondition, "unable to resolve DVR origin cluster")
	}

	// Check for existing active DVR in foghorn.artifacts. A retry can land here on a row a prior
	// attempt left in 'starting' (the storage node was told to record but the durable transition was
	// never confirmed). Do NOT blindly report already_started for that: reconcile it below.
	existingRow, scanErr := foghorndb.New(s.db).FindActiveDVRForStream(ctx, foghorndb.FindActiveDVRForStreamParams{
		StreamInternalName: sql.NullString{String: req.InternalName, Valid: true}, TenantID: req.TenantId,
	})
	existingHash, existingStatus, existingDispatch := existingRow.ArtifactHash, existingRow.Status.String, existingRow.DvrStartDispatch
	if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		// Unexpected DB error (not "no active DVR"): log and proceed as if none exists;
		// a genuine duplicate is still caught by the advisory-lock re-check below.
		s.logger.WithError(scanErr).WithField("internal_name", req.InternalName).Warn("Failed to check for existing active DVR")
	}

	if existingHash != "" && req.GetIngestGeneration() != "" {
		prepared, handoffErr := s.prepareDVRSourceHandoff(ctx, req, sourceNodeID, existingHash, existingDispatch)
		if handoffErr != nil {
			return nil, status.Errorf(codes.Unavailable, "recording source transition unavailable: %v", handoffErr)
		}
		if prepared {
			return s.respondExistingActiveDVR(ctx, req, existingHash, existingStatus, baseURL)
		}
		// A reconnect to the same Mist buffer continues the recording its previous
		// session left running there (the publisher's close does not stop it).
		hash, recordingStatus, adopted, adoptErr := s.adoptResumedDVR(ctx, req, sourceNodeID)
		if adoptErr != nil {
			s.logger.WithError(adoptErr).WithField("internal_name", req.InternalName).Error("Failed to adopt the resumed session's recording")
			return nil, status.Error(codes.Internal, "failed to adopt resumed recording")
		}
		if adopted {
			s.logger.WithFields(logging.Fields{
				"internal_name":     req.InternalName,
				"dvr_hash":          hash,
				"ingest_generation": req.GetIngestGeneration(),
				"source_node":       sourceNodeID,
			}).Info("Publisher resumed the stream on the same node; continuing its recording")
			return s.respondExistingActiveDVR(ctx, req, hash, recordingStatus, baseURL)
		}
	}

	if existingHash != "" && dvrRecordingSupersededSession(sql.NullString{String: existingDispatch, Valid: existingDispatch != ""}, sourceNodeID, req.GetIngestGeneration()) {
		// An ingest session is node-bound. This active DVR (any active status) was
		// started for a DIFFERENT source node than the one now live for the stream,
		// so it belongs to a superseded prior session (a reconnect is a new session,
		// here on another node). Do NOT adopt it and do NOT stop it from here: the
		// prior session's own STREAM_END finalizes it node-locally via
		// StopDVRForEndedSource, independent of stream ownership. Fall through and
		// record the new session fresh, instead of returning a false already_started
		// against a push that no longer captures anything.
		s.logger.WithFields(logging.Fields{
			"internal_name":     req.InternalName,
			"superseded_dvr":    existingHash,
			"superseded_status": existingStatus,
			"live_source_node":  sourceNodeID,
		}).Info("Existing DVR belongs to a superseded ingest session on another node; recording the new session fresh")
		existingHash = "" // fall through to create the new session's recording
	}

	if existingHash != "" {
		return s.respondExistingActiveDVR(ctx, req, existingHash, existingStatus, baseURL)
	}

	// Register DVR in Commodore business registry to get hash
	var dvrHash string
	var artifactInternalName string
	var playbackID string
	var streamID string
	// intentRequestID keys Foghorn's command ledger for this DVR create attempt (distinct
	// from the tracing requestID below). See docs/architecture/creation-saga.md.
	var intentRequestID string
	var registeredRetentionDays *int32
	// Guarantee a terminal ledger outcome for every exit past the intent mint: the defer
	// records 'rejected' only if 'accepted' ran but the artifact insert did not commit
	// (finalizeCreationCommand's own guard). Closes over intentRequestID + dvrHash.
	var ledgerProg creationLedgerProgress
	defer func() {
		retErr = s.finalizeCreationCommand(intentRequestID, req.TenantId, "dvr", dvrHash, &ledgerProg, retErr)
	}()
	if control.CommodoreClient != nil {
		regReq := &commodorepb.RegisterDVRRequest{
			TenantId:           req.TenantId,
			UserId:             req.GetUserId(),
			StreamId:           req.GetStreamId(),
			StreamInternalName: req.InternalName,
			OriginClusterId:    dvrCluster,
		}
		var regResp *commodorepb.RegisterDVRResponse
		regResp, err = control.CommodoreClient.RegisterDVR(ctx, regReq)
		if err != nil {
			s.logger.WithError(err).Error("Failed to register DVR with Commodore")
			return nil, status.Errorf(codes.Internal, "failed to register DVR: %v", err)
		}
		dvrHash = regResp.DvrHash
		artifactInternalName = regResp.GetInternalName()
		playbackID = regResp.GetPlaybackId()
		streamID = regResp.GetStreamId()
		intentRequestID = regResp.GetRequestId()
		registeredRetentionDays = regResp.RecordingRetentionDays
	} else {
		return nil, status.Error(codes.Unavailable, "Commodore not available")
	}

	// Record the DVR create attempt in-flight in the command ledger, keyed by the
	// intent request_id. Any pre-commit failure below terminalizes 'rejected' via the
	// deferred finalizer; the artifact insert records 'committed' in the same tx. If
	// 'accepted' cannot be written durably, FAIL the RPC before persisting anything.
	acceptState, acceptErr := s.recordCreationCommandAcceptedDurable(ctx, intentRequestID, req.TenantId, "dvr", dvrHash, &ledgerProg)
	if acceptErr != nil {
		s.logger.WithError(acceptErr).WithField("dvr_hash", dvrHash).Error("Failed to record accepted DVR creation command")
		if errors.Is(acceptErr, errCreationCommandIdentityMismatch) {
			return nil, status.Error(codes.FailedPrecondition, "request_id already used for a different artifact")
		}
		return nil, status.Errorf(codes.Unavailable, "failed to record DVR creation attempt: %v", acceptErr)
	}
	// A terminal retry of this DVR create attempt must not resume it. 'rejected' is
	// definitive; 'committed' means the DVR artifact is already durable, so report it as
	// already started rather than inserting a duplicate. (A fresh RegisterDVR normally
	// mints a new hash, so these branches only fire on a re-driven intent.)
	switch acceptState {
	case creationCommandRejected:
		return nil, status.Error(codes.FailedPrecondition, "DVR creation was terminally rejected")
	case creationCommandCommitted:
		return &sharedpb.StartDVRResponse{
			Status:        "already_started",
			DvrHash:       dvrHash,
			IngestHost:    baseURL,
			StorageHost:   storageHost,
			StorageNodeId: storageNodeID,
			PlaybackId:    playbackID,
		}, nil
	}

	// Generate request_id for tracing (distinct from artifact hash)
	requestID := uuid.New().String()

	// Store artifact lifecycle state in foghorn.artifacts. The DVR-policy
	// snapshot columns (dvr_window_seconds, dvr_chapter_mode, dvr_chapter_interval,
	// dvr_retention_days) capture the resolved policy at start time so finalize
	// months later applies the same policy even if the tenant's tier has changed
	// during the recording. retention_until is left NULL here — FinalizeDVR
	// computes it as ended_at + dvr_retention_days*24h (post-end semantics).
	// Stream config is authoritative: an explicit "none" stores an empty
	// mode, which the sweeper and finalizer skip, so the recording keeps live
	// rewind only. A request without a mode records window-sized chapters.
	chapterMode, chapterInterval := control.ResolveRecordingChapterPolicy(req.GetDvrChapterMode(), req.GetDvrChapterIntervalSeconds())
	retentionDays, retentionKnown := dvrRetentionDays(registeredRetentionDays, req.GetDvrPolicy())
	if !retentionKnown {
		s.logger.WithFields(logging.Fields{
			"tenant_id": req.GetTenantId(), "stream_id": streamID, "dvr_hash": dvrHash,
		}).Warn("Recording retention is unknown at start; the recording gets no expiry")
	}
	// Persist Commodore's resolved DVR process snapshot so the
	// rolling-DVR surface (dvr+<internal>) keeps serving lifecycle-specific
	// thumbnails/sprites across Foghorn restarts and process-cache TTL expiry.
	// Same snapshot pattern as dvr_window_seconds / dvr_chapter_mode.
	dvrProcessesJSON := req.GetProcessesJson()

	// Resolve the source runtime name + DTSC input and build the durable dvr_start_dispatch descriptor
	// (target node + every field to rebuild the DVRStartRequest, state='pending') BEFORE inserting the
	// row, so the descriptor is written ATOMICALLY with the 'requested' insert (same statement). A crash
	// after the row exists then ALWAYS leaves a descriptor the stale-'requested'/'starting' recovery
	// worker can find and resume — there is no window where a 'requested' row exists without one. These
	// resolutions can fail; because nothing is persisted yet, a failure just expires the Commodore
	// registry row we minted and returns, with no artifact row to finalize.
	sourceStreamName, sourceErr := dvrBoundSourceStreamName(ctx, req, sourceNodeID)
	if sourceErr != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "DVR source binding unavailable: %v", sourceErr)
	}
	fullDTSC := control.BuildDTSCURI(sourceNodeID, sourceStreamName, s.logger)
	if fullDTSC == "" {
		// No artifact row was written; the deferred finalizer records 'rejected' and
		// the Commodore sweep removes the catalog-only dvr_recordings row on abort.
		s.emitDVRStartFailure(req, "DTSC output not available on source node")
		return nil, status.Error(codes.Unavailable, "DTSC output not available on source node")
	}
	sourceBaseURL := fullDTSC
	if storageNodeID == sourceNodeID {
		sourceBaseURL = ""
	}
	// A source that can never be used must not leave a row. A name that cannot
	// be resolved now may resolve when recovery sends the start again.
	if _, addressErr := control.DVRSourceURL(ctx, req.GetTenantId(), sourceNodeID, storageNodeID, sourceBaseURL); errors.Is(addressErr, noderelay.ErrRefused) {
		s.emitDVRStartFailure(req, "source node address is not allowed for the storage node")
		return nil, status.Error(codes.FailedPrecondition, "source node address is not allowed for the storage node")
	}
	dispatchJSON, dispatchErr := json.Marshal(jobs.DVRStartDispatch{
		State:             jobs.DVRDispatchStatePending,
		NodeID:            storageNodeID,
		NodeBaseURL:       storageHost,
		SourceRuntimeName: sourceStreamName,
		SourceBaseURL:     sourceBaseURL,
		SourceNodeID:      sourceNodeID,
		IngestGeneration:  req.GetIngestGeneration(),
		SegmentSeconds:    int32(effective.SegmentDurationSeconds),
		WindowSeconds:     int32(effective.DVRWindowSeconds),
		MaxEntries:        int32(effective.MaxEntries),
		StreamID:          streamID,
		InternalName:      req.InternalName,
		DispatchedAt:      time.Now().Unix(),
	})
	if dispatchErr != nil {
		// Nothing persisted; the deferred finalizer records 'rejected' and the
		// Commodore sweep removes the catalog-only dvr_recordings row on abort.
		s.logger.WithError(dispatchErr).WithField("dvr_hash", dvrHash).Error("Failed to encode DVR start dispatch descriptor; not persisting DVR row")
		return nil, status.Error(codes.Internal, "failed to encode DVR start command attempt")
	}

	// Insert the DVR artifact row AND record the 'committed' ledger outcome in ONE
	// transaction (same shape as CreateClip/CreateVodUpload). A separate committed
	// write could otherwise fail after a durable DVR insert and leave a live recording
	// with a forever-'accepted' intent; committing them together removes that window.
	// On failure the deferred finalizer records 'rejected' and the Commodore sweep
	// removes the catalog-only dvr_recordings row on abort — no best-effort cleanup here.
	// errDVRRaceLost aborts the insert tx when a CONCURRENT start already created an
	// active DVR for this (stream, source node) during the RegisterDVR window. The
	// first existing-active check ran before RegisterDVR, so two starts (auto-record
	// + manual, or retries) can both pass it and reach here. A transactional
	// advisory lock keyed on (stream, source node) serializes those, and the loser
	// re-check finds the winner's row and abandons its own minted hash (the deferred
	// finalizer records 'rejected'; the Commodore sweep removes the orphaned intent).
	var raceWinnerHash, raceWinnerStatus string
	errDVRRaceLost := errors.New("dvr start lost concurrent race")
	if txErr := s.withArtifactLifecycleTx(ctx, func(tx *sql.Tx) error {
		queries := foghorndb.New(tx)
		// Serialize concurrent starts for the same session (auto-record + manual, or
		// retries): the duplicate-start re-check and the insert run under one advisory
		// lock, so two starts cannot both pass the check and register duplicate DVRs.
		if lockErr := queries.AcquireDVRStartLock(ctx, control.DVRStartLockKey(req.InternalName, sourceNodeID)); lockErr != nil {
			return lockErr
		}
		// Re-check under the lock: a concurrent winner may have inserted its row after
		// our up-front check. Key on the INGEST GENERATION when present so only a true
		// duplicate/retry of THIS publisher session is treated as the winner — a same-node
		// reconnect (same source node, NEW generation) must NOT match the prior session's
		// row and get adopted. When no generation is present (manual/legacy start) fall
		// back to source-node scoping. The uq_foghorn_artifacts_active_dvr_per_generation
		// index is the durable backstop if two starts for one generation still race here.
		winner, reErr := queries.FindDVRStartRaceWinner(ctx, foghorndb.FindDVRStartRaceWinnerParams{
			StreamInternalName: sql.NullString{String: req.InternalName, Valid: true}, TenantID: req.TenantId,
			IngestGeneration: req.GetIngestGeneration(), SourceNodeID: sourceNodeID,
		})
		if reErr == nil {
			raceWinnerHash, raceWinnerStatus = winner.ArtifactHash, winner.Status.String
			return errDVRRaceLost
		} else if !errors.Is(reErr, sql.ErrNoRows) {
			return reErr
		}
		if execErr := queries.InsertRequestedDVRArtifact(ctx, foghorndb.InsertRequestedDVRArtifactParams{
			ArtifactHash: dvrHash, StreamInternalName: sql.NullString{String: req.InternalName, Valid: true},
			InternalName: sql.NullString{String: artifactInternalName, Valid: artifactInternalName != ""}, StreamID: streamID,
			TenantID: req.TenantId, UserID: req.GetUserId(), RequestID: sql.NullString{String: requestID, Valid: true},
			OriginClusterID: sql.NullString{String: dvrCluster, Valid: true}, DvrWindowSeconds: int32(effective.DVRWindowSeconds),
			DvrChapterMode: chapterMode, DvrChapterInterval: int32(chapterInterval), DvrRetentionDays: retentionDays,
			DvrProcessesJson: dvrProcessesJSON, DispatchJson: string(dispatchJSON), IngestGeneration: req.GetIngestGeneration(),
		}); execErr != nil {
			return execErr
		}
		// Composed into the SAME tx so the 'committed' ledger row (with the artifact's
		// catalog_revision, read from the row just inserted above) is durable together
		// with the DVR artifact.
		if cmdErr := recordCreationCommandCommitted(ctx, tx, intentRequestID, req.TenantId, "dvr", dvrHash); cmdErr != nil {
			return cmdErr
		}
		return nil
	}); txErr != nil {
		if errors.Is(txErr, errDVRRaceLost) {
			// The deferred finalizer records 'rejected' for our abandoned intent.
			return s.respondExistingActiveDVR(ctx, req, raceWinnerHash, raceWinnerStatus, baseURL)
		}
		s.logger.WithFields(logging.Fields{
			"dvr_hash":      dvrHash,
			"internal_name": req.InternalName,
			"error":         txErr,
		}).Error("Failed to store DVR artifact in database")
		return nil, status.Error(codes.Internal, "failed to store DVR artifact")
	}
	// The DVR artifact row and its 'committed' ledger row committed together; the
	// deferred finalizer must not now record a contradictory 'rejected'.
	ledgerProg.committed = true

	// Store node assignment in foghorn.artifact_nodes. The recording
	// node is the origin (writes segments as they land); is_complete
	// stays false on this parent DVR row — it's a multi-file recording,
	// not a single relayable artifact. Completeness is registered per
	// chapter by the DVR chapter finalize, each under its own VOD hash.
	// Route through the transactional origin-registration path so a cache→origin
	// promotion emits UPDATED atomically (a raw upsert + presence-only refresh would
	// miss the role change).
	if err = control.RegisterDVRRecordingOrigin(ctx, dvrHash, storageNodeID, storageHost); err != nil {
		// The recording-origin row (foghorn.artifact_nodes) is what routes rolling-DVR playback and
		// targets the stop command; a DVR with no origin can be neither served nor cleanly stopped.
		// Fail the start HONESTLY rather than proceeding to command a recording with no durable origin.
		// Nothing was dispatched to the node yet, so finalizing the just-created 'requested' row failed
		// is a complete rollback. The stale-'starting' recovery worker re-runs this same registration on
		// re-dispatch, so a crash AFTER a successful registration is still reconciled.
		s.logger.WithError(err).WithField("dvr_hash", dvrHash).Error("Failed to store DVR recording-origin assignment; failing start")
		if final, finalErr := control.FinalizeDVR(ctx, dvrHash, control.FinalizeOptions{
			ReportedStatus: "failed",
			ReportedError:  fmt.Sprintf("recording-origin registration failed: %v", err),
			StorageNodeID:  storageNodeID,
		}); finalErr != nil && final.ArtifactStatus == "" {
			s.logger.WithError(finalErr).WithField("dvr_hash", dvrHash).Error("Failed to finalize DVR after recording-origin registration failure")
		}
		return nil, status.Error(codes.Internal, "failed to store DVR recording-origin assignment")
	}

	// DVR configuration. Effective live-window / segment / max_entries are
	// resolved by pkg/dvrpolicy above. The sidecar applies these values
	// verbatim and never interprets tier or cluster context.
	config := &ipcpb.DVRConfig{
		Enabled:          true,
		Format:           "ts",
		SegmentDuration:  int32(effective.SegmentDurationSeconds),
		DvrWindowSeconds: int32(effective.DVRWindowSeconds),
		MaxEntries:       int32(effective.MaxEntries),
		// The sidecar runs until Mist accepts a stop; FinalizeDVR computes
		// retention_until after the stream session ends.
		RetentionUntil: 0,
	}

	// Transition 'requested'->'starting' (guarded, tenant-scoped) and CHECK it committed (RowsAffected)
	// BEFORE telling the node to record. The dvr_start_dispatch descriptor is already durable from the
	// insert above; this UPDATE only advances the state, re-asserting the same descriptor so the "row is
	// 'starting' only with a descriptor present" invariant holds explicitly. If the update errors OR
	// matches zero rows (a concurrent stop/finalize already moved the row terminal), we MUST NOT send the
	// external start command: launching a recording with no durable backing is exactly the inconsistency
	// this ordering prevents. Return an error; nothing was sent, so there is nothing to compensate.
	// The NOT EXISTS clause is the close-before-start fence: if the publisher's
	// PUSH_INPUT_CLOSE already ended this recording's ingest generation while the
	// start was in flight, the transition matches zero rows and no start command is
	// sent — we never command a writer that nothing will stop. Recordings with no
	// bound generation (ingest_generation IS NULL) are unaffected. The insert above
	// is already committed, so a concurrent close's StopDVRForIngestSession can see
	// this row; this fence only covers the narrow window where the close's stop ran
	// before our insert committed and thus found nothing to claim.
	startingRows, startingErr := foghorndb.New(s.db).MarkDVRStarting(ctx, foghorndb.MarkDVRStartingParams{
		DispatchJson: string(dispatchJSON), ArtifactHash: dvrHash, TenantID: req.TenantId,
	})
	if startingErr != nil {
		s.logger.WithError(startingErr).WithFields(logging.Fields{
			"dvr_hash":  dvrHash,
			"tenant_id": req.TenantId,
		}).Error("Failed to persist DVR 'starting' command attempt; not sending start command")
		return nil, status.Error(codes.Internal, "failed to persist DVR start command attempt")
	}
	if startingRows == 0 {
		// Zero rows means either a concurrent stop/finalize already advanced the row, or
		// the close-before-start fence blocked the transition because this ingest
		// generation ended. Re-read to tell them apart: a row still 'requested' is the
		// fence firing on a row no stop path ever claimed (the close's stop ran before our
		// insert committed), so we own its finalization — leaving it 'requested' would
		// orphan a recording that was never commanded. A row already advanced is owned by
		// the concurrent stop path, which finalizes it.
		curStatus, reReadErr := foghorndb.New(s.db).GetArtifactStatusForTenant(ctx, foghorndb.GetArtifactStatusForTenantParams{
			ArtifactHash: dvrHash, TenantID: req.TenantId,
		})
		if reReadErr == nil && curStatus.String == "requested" {
			s.logger.WithFields(logging.Fields{
				"dvr_hash":          dvrHash,
				"tenant_id":         req.TenantId,
				"ingest_generation": req.GetIngestGeneration(),
			}).Info("Ingest session ended before DVR start dispatch (close-before-start); finalizing without commanding a recording")
			if final, finalErr := control.FinalizeDVR(ctx, dvrHash, control.FinalizeOptions{
				ReportedStatus: "failed",
				ReportedError:  "ingest session ended before DVR start dispatch (close-before-start)",
				StorageNodeID:  storageNodeID,
			}); finalErr != nil && final.ArtifactStatus == "" {
				s.logger.WithError(finalErr).WithField("dvr_hash", dvrHash).Error("Failed to finalize DVR after close-before-start")
			}
			return nil, status.Error(codes.FailedPrecondition, "ingest session ended before DVR start dispatch")
		}
		// The row left 'requested' before we could claim it (concurrent stop/finalize). Do not send.
		s.logger.WithFields(logging.Fields{
			"dvr_hash":  dvrHash,
			"tenant_id": req.TenantId,
		}).Error("DVR row left 'requested' before start-command persist; not sending start command")
		return nil, status.Error(codes.Aborted, "DVR start raced a concurrent stop before command dispatch")
	}

	// Send gRPC control message to storage Helmsman. source_runtime_name
	// is Foghorn-authoritative: Helmsman uses it verbatim as the Mist
	// push_start.stream arg, no silent live+ default for mist_native.
	sourceURL, err := control.DVRSourceURL(ctx, req.GetTenantId(), sourceNodeID, storageNodeID, sourceBaseURL)
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{"dvr_hash": dvrHash, "node_id": storageNodeID}).
			Error("DVR source address not usable; leaving 'starting' for recovery")
		return nil, status.Error(codes.Unavailable, "DVR source address unavailable; left for recovery")
	}
	dvrReq := &ipcpb.DVRStartRequest{
		DvrHash:           dvrHash,
		InternalName:      req.InternalName,
		SourceRuntimeName: sourceStreamName,
		SourceBaseUrl:     sourceURL,
		RequestId:         dvrHash,
		Config:            config,
		StreamId:          streamID,
		CommandGeneration: control.DVRStartCommandGeneration,
	}

	if err := control.SendDVRStart(storageNodeID, dvrReq); err != nil {
		if classifyDVRSendError(err) != dvrSendDefinitiveReject {
			// AMBIGUOUS send (transport/timeout/Unavailable/not-connected): the node MAY have accepted the
			// start before the error surfaced. Terminalizing here would mark a possibly-running recording
			// 'failed' and drop it out of the recovery scan. Instead leave the row 'starting' with its
			// durable dvr_start_dispatch descriptor (state 'pending') so DVRStartingRecoveryJob idempotently
			// re-dispatches — and, past the hard grace with no node progress, stops+finalizes. Return an
			// error so the caller may also retry (the sidecar treats a repeat start for the same hash+stream
			// as an ack), but do NOT finalize.
			s.logger.WithError(err).WithFields(logging.Fields{
				"dvr_hash": dvrHash,
				"node_id":  storageNodeID,
			}).Error("Ambiguous DVR start dispatch; leaving 'starting' for recovery reconciliation (not finalizing)")
			return nil, status.Error(codes.Unavailable, "DVR start dispatch ambiguous; left for recovery reconciliation")
		}
		// DEFINITIVE rejection: the node rejected the command outright and is NOT recording. Terminalize now.
		final, finalErr := control.FinalizeDVR(ctx, dvrHash, control.FinalizeOptions{
			ReportedStatus: "failed",
			ReportedError:  fmt.Sprintf("storage node rejected DVR start: %v", err),
			StorageNodeID:  storageNodeID,
		})
		if finalErr != nil && final.ArtifactStatus == "" {
			s.logger.WithError(finalErr).WithField("dvr_hash", dvrHash).Error("Failed to finalize DVR after storage start rejection")
		}
		// control.FinalizeDVR above owns and commits the terminal FAILED state AND its FAILED lifecycle
		// event atomically (setArtifactFailed enqueues it in-tx). We do NOT enqueue a second FAILED event
		// here — that produced duplicate terminal history.

		s.logger.WithFields(logging.Fields{
			"dvr_hash": dvrHash,
			"node_id":  storageNodeID,
			"error":    err,
		}).Error("Storage node definitively rejected DVR start request")
		return nil, status.Error(codes.Internal, "failed to start DVR on storage node")
	}
	// The node's first progress report is the authoritative "recording" ack. The storage sidecar
	// (api_sidecar DVRManager) sets its job Status to "recording" once Mist is actually writing
	// segments and emits a DVRProgress control message; Foghorn's processDVRProgress -> ApplyDVRProgress
	// -> UpdateDVRProgressByHash promotes the artifact 'starting'->'recording' (guarded on
	// status IN ('requested','starting','recording')). That first progress event — NOT this RPC — is the
	// authoritative "recording" signal. So StartDVR must NOT optimistically claim 'recording': after the
	// node ACCEPTS the start command we leave the row 'starting' and let the node's confirmation drive
	// the recording transition. We report Status "starting" (honest "start requested"), never a
	// "started"/"recording"-as-confirmed with no evidence.
	//
	// We still commit the STARTED lifecycle event here (start command was durably persisted and
	// dispatched) in ONE transaction so the event can't be lost. The tx does NOT change status; it only
	// guards that the row is still in a startable/recording state (a concurrent stop/finalize may have
	// moved it terminal after SendDVRStart) so no STARTED event is minted for a dead artifact. A tx
	// failure is NOT fatal and drives NO compensating stop: the node accepted the recording and the row
	// is already durably 'starting' with its dvr_start_dispatch descriptor, so a lost STARTED event
	// leaves node progress and DVRStartingRecoveryJob to reconcile the row.
	dvrData := buildDVRStartedLifecycleData(req, dvrHash, dvrCluster, streamID)
	if txErr := s.withArtifactLifecycleTx(ctx, func(tx *sql.Tx) error {
		// Guard only — the row stays 'starting' (or 'recording' if the node already confirmed between
		// our persist above and here). A terminal status means a concurrent stop/finalize won; abort so
		// we emit no STARTED event for an artifact that is no longer starting.
		affected, execErr := foghorndb.New(tx).TouchStartedDVR(ctx, foghorndb.TouchStartedDVRParams{
			ArtifactHash: dvrHash, TenantID: req.TenantId,
		})
		if execErr != nil {
			return execErr
		}
		if affected == 0 {
			return errDVRStartRaced
		}
		return artifactoutbox.EnqueueDVRLifecycleTx(ctx, tx, dvrData)
	}); txErr != nil {
		// The node ACCEPTED the start and the row is durably 'starting' with its dvr_start_dispatch
		// descriptor (persisted before send). The only work this tx does is emit the STARTED lifecycle
		// event, so its failure does NOT mean the recording failed — we neither compensate-stop nor mark
		// the row failed here. Two cases:
		//   - errDVRStartRaced (guard matched 0 rows): a concurrent stop/finalize already moved the row
		//     terminal and owns tearing the node down (every concurrent terminalizer issues its own stop).
		//     Emit no STARTED event for a dead artifact; report the honest superseded result.
		//   - any other error (outbox/DB): the row stays 'starting'/'pending'. The node's first progress
		//     promotes it to 'recording', or the DVRStartingRecoveryJob deadline path stops+finalizes.
		//     Warn and fall through to return the honest 'starting' status rather than a fatal error that
		//     would imply the recording never started.
		if errors.Is(txErr, errDVRStartRaced) {
			s.logger.WithError(txErr).WithField("dvr_hash", dvrHash).Warn("DVR started on storage node but the row was concurrently moved terminal; STARTED event not emitted, concurrent stop/finalize owns teardown")
			return nil, status.Error(codes.Aborted, "DVR start superseded by a concurrent stop")
		}
		s.logger.WithError(txErr).WithField("dvr_hash", dvrHash).Warn("DVR started on storage node but STARTED lifecycle event failed to commit; row left 'starting'/'pending' for progress + recovery reconciliation")
	}

	// Reflect the honest in-flight status. The row is 'starting'; the node's first DVRProgress promotes
	// it to 'recording' (which ApplyDVRProgress also mirrors onto this stream-instance dvr_status).
	state.DefaultManager().UpdateStreamInstanceInfo(req.InternalName, storageNodeID, map[string]any{
		"dvr_status": "starting",
		"dvr_hash":   dvrHash,
	})

	return &sharedpb.StartDVRResponse{
		Status:        "starting",
		DvrHash:       dvrHash,
		IngestHost:    baseURL,
		StorageHost:   storageHost,
		StorageNodeId: storageNodeID,
		PlaybackId:    playbackID,
	}, nil
}

// dvrSourceStreamName returns the Mist runtime name of the source stream
// for a DVR push. Prefers the registry's RuntimeName (IngestMode-aware:
// live+ for push, pull+ for pull, bare for mist_native). Falls back to
// the observed Mist instance name and finally to the bare internal name.
// Never defaults to live+ when the mode is unknown — that would mis-route
// DVR for mist_native sources.
func dvrSourceStreamName(internalName string) string {
	internalName = strings.TrimSpace(internalName)
	if internalName == "" {
		return ""
	}
	// Registry is authoritative when IngestMode is known: returns the
	// canonical runtime name (bare for mist-native, live+/pull+ for
	// push/pull). Bare-matches-internal isn't a "no entry" signal —
	// check IngestMode directly so mist-native sources don't fall
	// through to the observed-state path that only recognises `+`-bearing
	// names.
	if control.StreamRegistryInstance != nil {
		entry, err := control.StreamRegistryInstance.ResolveSourceByInternalName(context.Background(), internalName)
		if err == nil && entry.IngestMode != 0 {
			return control.RuntimeNameFor(entry.IngestMode, entry.InternalName)
		}
	}
	// Cold-cache fallback: trust the observed Mist instance name when it
	// carries a prefix. Bare observed names fall through to bare
	// internal_name — never to a silent live+ default.
	if ss := state.DefaultManager().GetStreamState(internalName); ss != nil {
		observed := strings.TrimSpace(ss.StreamName)
		if observed != "" && strings.Contains(observed, "+") {
			return control.MistSourceNameFromObservedStream(observed)
		}
	}
	return internalName
}

func dvrBoundSourceStreamName(ctx context.Context, req *sharedpb.StartDVRRequest, node string) (string, error) {
	if generation := req.GetIngestGeneration(); generation != "" {
		return control.PublisherRuntimeForGeneration(ctx, req.GetTenantId(), req.GetInternalName(), node, generation)
	}
	if registry := control.StreamRegistryInstance; registry != nil {
		entry, found, err := registry.SourceSnapshot(ctx, req.GetTenantId(), req.GetInternalName())
		if err != nil {
			return "", err
		}
		if found {
			for _, loc := range entry.Locations {
				if loc.SourceRuntimeName != "" {
					return registry.NodeRuntimeName(ctx, req.GetTenantId(), req.GetInternalName(), node)
				}
			}
		}
	}
	return dvrSourceStreamName(req.GetInternalName()), nil
}

func clipLiveSourceStreamName(ctx context.Context, req *sharedpb.CreateClipRequest, sourceNode ...string) (string, error) {
	internalName := strings.TrimSpace(req.GetStreamInternalName())
	if internalName == "" {
		return "", fmt.Errorf("stream_internal_name is required")
	}
	if control.StreamRegistryInstance != nil {
		entry, err := control.StreamRegistryInstance.ResolveSourceByInternalName(ctx, internalName)
		if err == nil && entry.IngestMode != 0 {
			for _, loc := range entry.Locations {
				if loc.SourceRuntimeName != "" {
					if len(sourceNode) == 0 || sourceNode[0] == "" {
						return "", fmt.Errorf("isolated live clip requires its selected source node")
					}
					return control.StreamRegistryInstance.NodeRuntimeName(ctx, req.GetTenantId(), internalName, sourceNode[0])
				}
			}
			return control.RuntimeNameFor(entry.IngestMode, entry.InternalName), nil
		}
	}
	if control.CommodoreClient == nil {
		return "", fmt.Errorf("commodore client unavailable")
	}
	resp, err := control.CommodoreClient.ResolveStreamContext(ctx, "", "", internalName, req.GetClusterId())
	if err != nil {
		return "", err
	}
	if !resp.GetAdmitted() || resp.GetInternalName() == "" {
		return "", fmt.Errorf("stream context rejected: %s", resp.GetAdmissionReason())
	}
	ingestMode, modeErr := control.IngestModeFromWire(resp.GetIngestMode())
	if modeErr != nil {
		return "", fmt.Errorf("ingest_mode %q: %w", resp.GetIngestMode(), modeErr)
	}
	if control.StreamRegistryInstance != nil {
		control.StreamRegistryInstance.UpsertLocalSource(control.StreamEntry{
			StreamID:        resp.GetStreamId(),
			TenantID:        resp.GetTenantId(),
			PlaybackID:      resp.GetPlaybackId(),
			InternalName:    resp.GetInternalName(),
			IngestMode:      ingestMode,
			OriginClusterID: resp.GetOriginClusterId(),
		})
	}
	return control.RuntimeNameFor(ingestMode, resp.GetInternalName()), nil
}

// StopDVR stops an active DVR recording
func (s *FoghornGRPCServer) StopDVR(ctx context.Context, req *sharedpb.StopDVRRequest) (*sharedpb.StopDVRResponse, error) {
	if req.DvrHash == "" {
		return nil, status.Error(codes.InvalidArgument, "dvr_hash is required")
	}
	// NOTE: tenant_id validation now happens at Commodore level

	// Get DVR artifact info
	dvrRow, err := foghorndb.New(s.db).GetDVRForStop(ctx, foghorndb.GetDVRForStopParams{
		ArtifactHash: req.DvrHash, TenantID: req.GetTenantId(),
	})

	if errors.Is(err, sql.ErrNoRows) {
		streamID := ""
		if req.StreamId != nil {
			streamID = *req.StreamId
		}
		handled, forwardErr := s.forwardArtifactToFederation(ctx, "stop_dvr", req.DvrHash, req.GetTenantId(), streamID)
		if forwardErr != nil {
			return nil, status.Error(codes.Internal, "failed to forward DVR stop")
		}
		if handled {
			return &sharedpb.StopDVRResponse{Success: true, Message: "DVR stopped via federation"}, nil
		}
		return nil, status.Error(codes.NotFound, "DVR recording not found")
	} else if err != nil {
		s.logger.WithError(err).Error("Failed to fetch DVR artifact")
		return nil, status.Error(codes.Internal, "failed to fetch DVR artifact")
	}
	dvrStatus := dvrRow.Status.String
	sizeBytes, startedAt, endedAt := dvrRow.SizeBytes, dvrRow.StartedAt, dvrRow.EndedAt

	// Get node_id from artifact_nodes. Finalization retry can still run without
	// one, but an active stop needs a storage node to receive the Mist stop.
	nodeRow, nodeErr := foghorndb.New(s.db).LatestArtifactNodeWithSize(ctx, req.DvrHash)
	if nodeErr != nil && !errors.Is(nodeErr, sql.ErrNoRows) {
		s.logger.WithError(nodeErr).WithField("dvr_hash", req.DvrHash).Warn("Failed to look up storage node for DVR stop")
	}
	nodeID, nodeSizeBytes := nodeRow.NodeID, nodeRow.SizeBytes

	switch dvrStatus {
	case "finalizing":
		retrySizeBytes := uint64(0)
		if sizeBytes.Valid && sizeBytes.Int64 > 0 {
			retrySizeBytes = uint64(sizeBytes.Int64)
		} else if nodeSizeBytes.Valid && nodeSizeBytes.Int64 > 0 {
			retrySizeBytes = uint64(nodeSizeBytes.Int64)
		}
		retryDurationSeconds := int64(0)
		if startedAt.Valid && endedAt.Valid && endedAt.Time.After(startedAt.Time) {
			retryDurationSeconds = int64(endedAt.Time.Sub(startedAt.Time).Seconds())
		}
		go func() {
			retryCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			final, finalErr := control.FinalizeDVR(retryCtx, req.DvrHash, control.FinalizeOptions{
				ReportedStatus:  dvrStatus,
				DurationSeconds: retryDurationSeconds,
				SizeBytes:       retrySizeBytes,
				StorageNodeID:   nodeID,
			})
			if finalErr != nil {
				s.logger.WithError(finalErr).WithFields(logging.Fields{
					"dvr_hash":     req.DvrHash,
					"final_status": final.ArtifactStatus,
				}).Warn("Stale DVR finalization retry failed")
			}
			if final.ArtifactStatus != "" && !final.NoOp {
				if applyErr := state.DefaultManager().ApplyDVRStopped(context.Background(), req.DvrHash, final.ArtifactStatus, retryDurationSeconds, retrySizeBytes, final.ManifestPath, "", nodeID); applyErr != nil {
					s.logger.WithError(applyErr).WithField("dvr_hash", req.DvrHash).Warn("ApplyDVRStopped after stale finalization retry failed")
				}
			}
		}()
		return &sharedpb.StopDVRResponse{
			Success: true,
			Message: "DVR finalization retry scheduled",
		}, nil
	case "completed", "completed_partial", "failed", "ready", "deleted":
		return &sharedpb.StopDVRResponse{
			Success: false,
			Message: fmt.Sprintf("DVR recording already finished with status: %s", dvrStatus),
		}, nil
	}

	// Claim-before-send via the shared primitive: durably record status='stopping' +
	// stop_pending (guarded on active status, so a fast DVRStopped that already finalized
	// this row is NOT overwritten back to 'stopping') BEFORE dispatching, then send
	// best-effort. A lost/accepted send is redriven by DVRStartingRecoveryJob, so a durable
	// claim is a real success — no more send-then-write with a silently-swallowed DB error.
	claims, claimErr := control.ClaimDVRStops(ctx, s.db,
		`artifact_hash = $1 AND tenant_id = $2`, req.DvrHash, req.GetTenantId())
	if claimErr != nil {
		s.logger.WithError(claimErr).WithField("dvr_hash", req.DvrHash).Error("Failed to claim DVR stop obligation")
		return nil, status.Error(codes.Internal, "failed to claim DVR stop obligation")
	}
	if len(claims) == 0 {
		// The row went terminal between the status read above and the claim (a concurrent
		// finalize). Nothing active to stop — report honestly rather than a false 'stopping'.
		return &sharedpb.StopDVRResponse{
			Success: false,
			Message: "DVR recording already finishing",
		}, nil
	}
	control.DispatchDVRStops(claims, s.logger)
	return &sharedpb.StopDVRResponse{
		Success: true,
		Message: "DVR recording stopping",
	}, nil
}

// withArtifactLifecycleTx runs fn inside a single transaction and commits it, so a durable state
// transition and its lifecycle outbox row commit atomically (or not at all). The outbox drain
// worker — not the producer — owns Decklog delivery, so this must never gate on decklogClient.
// fn is replayed on retryable serialization/schema errors, so it must only write through tx and
// reset any captured outputs before assigning them.
func (s *FoghornGRPCServer) withArtifactLifecycleTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return database.WithRetryablePostgresTx(ctx, s.db, nil, fn)
}

// DeleteDVR deletes a DVR recording and its files
func (s *FoghornGRPCServer) DeleteDVR(ctx context.Context, req *sharedpb.DeleteDVRRequest) (*sharedpb.DeleteDVRResponse, error) {
	if req.DvrHash == "" {
		return nil, status.Error(codes.InvalidArgument, "dvr_hash is required")
	}
	// NOTE: tenant_id validation now happens at Commodore level

	// Get DVR artifact info
	dvrRow, err := foghorndb.New(s.db).GetDVRForDeletion(ctx, foghorndb.GetDVRForDeletionParams{
		ArtifactHash: req.DvrHash, TenantID: req.GetTenantId(),
	})

	if errors.Is(err, sql.ErrNoRows) {
		handled, forwardErr := s.forwardArtifactDeletionToFederation(ctx, "delete_dvr", req.DvrHash, req.GetTenantId(), deletionRequester(ctx, req.GetRequestedByUserId()))
		if forwardErr != nil {
			return nil, status.Error(codes.Internal, "failed to forward DVR deletion")
		}
		if handled {
			return &sharedpb.DeleteDVRResponse{Success: true, Message: "DVR deleted via federation"}, nil
		}
		return nil, status.Error(codes.NotFound, "DVR recording not found")
	} else if err != nil {
		s.logger.WithError(err).Error("Failed to fetch DVR artifact")
		return nil, status.Error(codes.Internal, "failed to fetch DVR artifact")
	}
	dvrStatus := dvrRow.Status.String

	// Get node_id from artifact_nodes
	nodeID, nodeErr := foghorndb.New(s.db).LatestArtifactNodeID(ctx, req.DvrHash)
	if nodeErr != nil && !errors.Is(nodeErr, sql.ErrNoRows) {
		return nil, status.Error(codes.Internal, "failed to resolve DVR node")
	}

	// If still recording, DURABLY claim the stop obligation before the terminal delete —
	// routed through the same claim-before-send primitive as every other stop path, not a
	// best-effort raw send whose failure was swallowed. The obligation (stop_pending) is
	// durable, so a lost send is redriven by DVRStartingRecoveryJob rather than leaving a
	// live Mist writer behind a deleted row.
	if dvrStatus == "recording" || dvrStatus == "requested" || dvrStatus == "starting" {
		claims, claimErr := control.ClaimDVRStops(ctx, s.db,
			`artifact_hash = $1 AND tenant_id = $2`, req.DvrHash, req.GetTenantId())
		if claimErr != nil {
			s.logger.WithError(claimErr).WithField("dvr_hash", req.DvrHash).Error("Failed to claim DVR stop before delete")
			return nil, status.Error(codes.Internal, "failed to claim DVR stop before delete")
		}
		control.DispatchDVRStops(claims, s.logger)
	}

	// DURABLE STATE FIRST: soft-delete the parent DVR, cascade its child chapter artifacts, and
	// remove the chapter rows — all in ONE transaction — BEFORE deleting any bytes. A byte-first
	// delete could leave an active catalog row whose bytes are already gone (on a subsequent DB
	// failure), or leave active children the purge job can never discover. Because parent+children
	// are marked deleted here, the standard orphan/purge flow reclaims ALL their bytes.
	childHashes, parentTransitioned, delErr := control.SoftDeleteDVRAndChapters(ctx, req.DvrHash, req.GetTenantId(), deletionRequester(ctx, req.GetRequestedByUserId()))
	if delErr != nil {
		s.logger.WithError(delErr).WithField("dvr_hash", req.DvrHash).Error("Failed to soft-delete DVR recording")
		return nil, status.Error(codes.Internal, "failed to delete DVR recording")
	}

	// The catalog drops the DVR's and its chapters' playback IDs only when the
	// artifact reconciler projects the deletion; kick it now rather than leave
	// them listed as ready until the next unrelated pass. A repeated delete
	// that only repaired children needs the projection as well.
	control.NotifyCatalogDirty()
	// A DVR resolves through its owning cell on every play; its chapters are
	// the artifacts peers adopt as pointers.
	s.retirePeerArtifactPointers(ctx, req.GetTenantId(), childHashes...)

	// Already-deleted parent (idempotent re-delete, or the losing side of a concurrent delete): the
	// cascade above still repaired any children that were never soft-deleted, so report
	// their hashes for the caller's catalog cascade — but return Success=false so the Gateway does
	// NOT emit a duplicate API deletion event. No physical cleanup: the parent's bytes were already
	// reclaimed (or are pending) from the original delete.
	if !parentTransitioned {
		return &sharedpb.DeleteDVRResponse{
			Success:              false,
			Message:              "DVR recording is already deleted",
			DeletedChapterHashes: childHashes,
		}, nil
	}
	s.logger.WithFields(logging.Fields{"dvr_hash": req.DvrHash, "chapters": len(childHashes)}).Info("DVR recording + chapters soft-deleted (durable state committed)")

	cleanupError := ""

	// Now physical cleanup (retryable; failure only marks cleanup-pending — the durable delete
	// already committed, and the orphan/purge job reclaims any bytes left behind).
	if nodeID != "" {
		requestID := uuid.NewString()
		deleteReq := &ipcpb.DVRDeleteRequest{
			DvrHash:   req.DvrHash,
			RequestId: requestID,
		}
		if errDelete := control.SendDVRDelete(nodeID, deleteReq); errDelete != nil {
			cleanupError = fmt.Sprintf("node cleanup pending: %v", errDelete)
			s.logger.WithFields(logging.Fields{
				"dvr_hash": req.DvrHash,
				"node_id":  nodeID,
				"error":    errDelete,
			}).Warn("Failed to send DVR delete to storage node, will be cleaned up later")
		} else {
			s.logger.WithFields(logging.Fields{
				"dvr_hash":   req.DvrHash,
				"node_id":    nodeID,
				"request_id": requestID,
			}).Info("Sent DVR delete request to storage node")
		}
	}
	s.sendDeleteToRelayCacheNodes(ctx, req.TenantId, "vod", nil, childHashes...)

	s.deleteArtifactBytesAfterCommit(artifacts.ArtifactRef{
		Hash:                req.DvrHash,
		Type:                "dvr",
		TenantID:            req.GetTenantId(),
		StreamInternal:      dvrRow.StreamInternalName,
		StorageClusterID:    dvrRow.StorageClusterID.String,
		OriginClusterID:     dvrRow.OriginClusterID.String,
		ActiveObjectKey:     dvrRow.ActiveObjectKey.String,
		ActiveDtshKey:       dvrRow.ActiveDtshKey.String,
		PendingObjectKey:    dvrRow.SyncObjectKey.String,
		DurableBackendLocal: dvrRow.DurableBackendLocal,
		BackendID:           dvrRow.BackendID.String,
	})

	// The DVR-deleted (and per-chapter VOD-deleted) lifecycle events were already enqueued
	// DURABLY inside SoftDeleteDVRAndChapters' transaction — no separate loss-prone emit here.

	message := "DVR recording deleted successfully"
	if cleanupError != "" {
		message = "DVR recording deleted (" + cleanupError + ")"
	}
	return &sharedpb.DeleteDVRResponse{
		Success:              true,
		Message:              message,
		DeletedChapterHashes: childHashes,
	}, nil
}

// VIEWER CONTROL SERVICE IMPLEMENTATION

// ResolveViewerEndpoint resolves the best endpoint(s) for a viewer. Every resolved playback leaves
// with its FrameWorks playback session stamped on all of its URLs.
func (s *FoghornGRPCServer) ResolveViewerEndpoint(ctx context.Context, req *sharedpb.ViewerEndpointRequest) (*sharedpb.ViewerEndpointResponse, error) {
	preview := &ownerPreviewAdmission{}
	response, err := s.resolveViewerEndpoint(context.WithValue(ctx, ownerPreviewAdmissionKey{}, preview), req)
	if err != nil {
		return nil, err
	}
	stamped, sessionErr := control.WithViewerSession(response)
	if sessionErr != nil {
		return nil, status.Error(codes.Internal, sessionErr.Error())
	}
	control.AppendOwnerPreview(stamped, preview.token)
	return stamped, nil
}

// ownerPreviewAdmission records the owner preview token that admitted a
// resolve of an unverified account's content, so the resolved URLs carry it
// to the media node's own admission.
type ownerPreviewAdmission struct{ token string }

type ownerPreviewAdmissionKey struct{}

// admitUnverifiedViewer refuses a public viewer of an unverified account's
// content and admits the owner's preview.
func admitUnverifiedViewer(ctx context.Context, accountUnverified bool, tenantID, previewToken string) error {
	if !accountUnverified {
		return nil
	}
	if control.UnverifiedPlaybackRefusal(true, tenantID, previewToken) != nil {
		return grpcutil.StreamNotPublicError()
	}
	if admission, ok := ctx.Value(ownerPreviewAdmissionKey{}).(*ownerPreviewAdmission); ok {
		admission.token = previewToken
	}
	return nil
}

func (s *FoghornGRPCServer) resolveViewerEndpoint(ctx context.Context, req *sharedpb.ViewerEndpointRequest) (*sharedpb.ViewerEndpointResponse, error) {
	ctx = control.MediaRequestContext(ctx, "viewer_grpc")
	if req.ContentId == "" {
		return nil, status.Error(codes.InvalidArgument, "content_id is required")
	}

	paymentHeader := x402.GetPaymentHeaderFromContext(ctx)
	var resolution *control.ContentResolution
	var localAuthority localViewerAuthority
	localUsed := false
	var err error
	resolution, localAuthority, localUsed, err = s.resolveLocalViewerContent(ctx, req.ContentId)
	if localUsed && err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "content not found")
		}
		return nil, status.Errorf(codes.Unavailable, "local media authority unavailable: %v", err)
	}
	if resolution == nil {
		// Unready shadow state and transient local-store failures use the connected
		// evaluator. Payment settlement is applied after identity resolution and
		// cannot opt a caller out of a marked denial, tombstone, or hard expiry.
		resolution, err = control.ResolveContent(ctx, req.ContentId)
		if err != nil {
			return nil, status.Errorf(codes.NotFound, "failed to resolve content: %v", err)
		}
	}
	resolvedType := resolution.ContentType
	s.logger.WithFields(logging.Fields{
		"content_id":   req.ContentId,
		"content_type": resolvedType,
	}).Info("Resolved content type from ID")

	// The platform referrer blocklist covers public content too, so it runs
	// before payment, billing, playback policy and endpoint selection.
	if s.refuseBlockedResolveReferrer(ctx, req, resolution) {
		return nil, status.Error(codes.PermissionDenied, "playback access denied")
	}

	resourcePath := "viewer://" + req.ContentId
	x402Processed := false
	clientIP := req.GetViewerIp()

	if paymentHeader != "" && s.purserClient != nil && resolution.TenantId != "" {
		if errOwner := s.refusePaymentForInactiveOwner(ctx, resolution, localAuthority, localUsed); errOwner != nil {
			return nil, errOwner
		}
		paid, errPay := s.handleX402ViewerPayment(ctx, resolution.TenantId, resourcePath, paymentHeader, clientIP)
		if errPay != nil {
			return nil, errPay
		}
		x402Processed = paid
	}

	// Check billing status for the content owner
	var resolvedBilling *triggers.BillingStatus
	if localUsed {
		paymentRequired, denied := localTenantDenial(localAuthority.tenant.Authority)
		if paymentRequired {
			return nil, s.paymentRequiredError(ctx, resolution.TenantId, resourcePath, "payment required - content owner is not currently authorized")
		}
		if denied {
			return nil, status.Error(codes.PermissionDenied, "content owner is not active")
		}
	} else if s.cacheInvalidator != nil && resolution.TenantId != "" {
		billingTarget := control.PlaybackPolicyTarget{ContentID: resolution.ContentId, InternalName: resolution.InternalName}
		if !resolution.LocalAuthority {
			billingTarget = control.ResolvePlaybackPolicyTarget(ctx, resolution.ContentId, resolution.InternalName)
		}
		billingInternalName := billingTarget.InternalName
		billing := s.viewerBillingStatus(ctx, billingInternalName, resolution.TenantId, x402Processed)
		resolvedBilling = billing
		if billing == nil || billing.State == triggers.BillingStatusUnavailable {
			s.logger.WithFields(logging.Fields{
				"content_id": req.ContentId,
				"tenant_id":  resolution.TenantId,
			}).Warn("Viewer billing authority unavailable")
			return nil, status.Error(codes.Unavailable, "billing authority unavailable")
		}
		if billing.DeniedReason != "" {
			return nil, status.Error(codes.PermissionDenied, "content owner is not active")
		}
		// Hard block: tenant suspended (balance < -$10)
		if billing.IsSuspended {
			if x402Processed {
				return nil, status.Error(codes.Unavailable, "payment processed but updated billing status is still pending; retry safely")
			}
			s.logger.WithFields(logging.Fields{
				"content_id": req.ContentId,
				"tenant_id":  resolution.TenantId,
			}).Warn("Rejecting viewer: content owner suspended")
			return nil, s.paymentRequiredError(ctx, resolution.TenantId, resourcePath, "payment required - owner account suspended")
		}
		// Soft block: balance negative for prepaid (return 402-equivalent)
		if billing.BillingModel == "prepaid" && billing.IsBalanceNegative {
			if x402Processed {
				return nil, status.Error(codes.Unavailable, "payment processed but updated billing status is still pending; retry safely")
			}
			s.logger.WithFields(logging.Fields{
				"content_id": req.ContentId,
				"tenant_id":  resolution.TenantId,
			}).Warn("Rejecting viewer: content owner balance exhausted (402)")
			return nil, s.paymentRequiredError(ctx, resolution.TenantId, resourcePath, "payment required - content owner needs to top up balance")
		}
		if billing.State == triggers.BillingStatusDenied {
			return nil, status.Error(codes.PermissionDenied, "content owner is not active")
		}
	}
	accountUnverified := (localUsed && localAuthority.tenant.Authority.GetAccountUnverified()) ||
		(resolvedBilling != nil && resolvedBilling.AccountUnverified)
	if trustErr := admitUnverifiedViewer(ctx, accountUnverified, resolution.TenantId, req.GetOwnerPreviewToken()); trustErr != nil {
		s.logger.WithFields(logging.Fields{
			"content_id": req.ContentId,
			"tenant_id":  resolution.TenantId,
		}).Info("Rejecting public viewer: content owner account is unverified")
		return nil, trustErr
	}
	if !localUsed && resolvedBilling != nil {
		if observer, ok := s.cacheInvalidator.(interface {
			ObserveConnectedPlayback(context.Context, string, *control.ContentResolution, *triggers.BillingStatus)
		}); ok {
			observer.ObserveConnectedPlayback(ctx, req.ContentId, resolution, resolvedBilling)
		}
	}
	if resolution.RequiresAuth {
		if authErr := s.enforceResolvePlaybackPolicy(ctx, req, resolution); authErr != nil {
			return nil, authErr
		}
	}

	// GeoIP resolution
	// IMPORTANT: default to NaN so missing GeoIP does not look like a real (0,0) coordinate.
	lat, lon := math.NaN(), math.NaN()
	viewerIP := req.GetViewerIp()

	if viewerIP != "" && s.geoipReader != nil {
		if geoData := geoip.LookupCached(ctx, s.geoipReader, s.geoipCache, viewerIP); geoData != nil {
			lat = geoData.Latitude
			lon = geoData.Longitude
		}
	}

	var response *sharedpb.ViewerEndpointResponse

	switch resolvedType {
	case "live":
		response, err = s.resolveLiveViewerEndpoint(ctx, req, lat, lon, resolution.RoutingInternalName(), resolution.TenantId, resolution.StreamId, resolution.OriginClusterID, resolution.ClusterPeers, resolution.ActiveIngestClusterID, resolution.OfficialClusterID, resolution.AllowPlatformSharedPlayback || !resolution.LocalAuthority)
	case "dvr":
		response, err = s.resolveDVRViewerEndpoint(ctx, req, lat, lon, resolution)
	case "clip", "vod", "chapter":
		response, err = s.resolveArtifactViewerEndpoint(ctx, req, lat, lon, resolution)
	default:
		return nil, status.Error(codes.InvalidArgument, "content_type must resolve to 'live', 'dvr', 'clip', 'vod', or 'chapter'")
	}

	if err != nil {
		entry := s.logger.WithError(err).WithFields(logging.Fields{
			"content_type": resolvedType,
			"content_id":   req.ContentId,
		})
		if status.Code(err) == codes.NotFound {
			entry.Info("Resolved content has no playable artifact in this cell")
		} else {
			entry.Log(viewerResolveFailureLevel(err), "Failed to resolve viewer endpoint")
		}
		return nil, err
	}

	// A live viewer's reservation was made by the destination cell's preparation,
	// and the endpoint URLs already carry its ID.
	return response, nil
}

// viewerBillingStatus reads the same complete tenant-admission projection for
// normal and post-payment admission. Settlement may change billing state, so it
// invalidates that projection before the one allowed fresh read; it must never
// replace tenant-active authority with a billing-only Purser response.
// refusePaymentForInactiveOwner refuses a viewer's payment before it is settled
// when no payment could make the owner's content playable: the owner is not
// active, or their state cannot be read.
func (s *FoghornGRPCServer) refusePaymentForInactiveOwner(ctx context.Context, resolution *control.ContentResolution, local localViewerAuthority, localUsed bool) error {
	if localUsed {
		if paymentRequired, denied := localTenantDenial(local.tenant.Authority); denied && !paymentRequired {
			return status.Error(codes.PermissionDenied, "content owner is not active")
		}
		return nil
	}
	if s.cacheInvalidator == nil {
		return nil
	}
	billing := s.viewerBillingStatus(ctx, resolution.InternalName, resolution.TenantId, false)
	if billing == nil || billing.State == triggers.BillingStatusUnavailable {
		return status.Error(codes.Unavailable, "billing authority unavailable")
	}
	if billing.DeniedReason != "" {
		return status.Error(codes.PermissionDenied, "content owner is not active")
	}
	return nil
}

func (s *FoghornGRPCServer) viewerBillingStatus(ctx context.Context, internalName, tenantID string, paymentProcessed bool) *triggers.BillingStatus {
	if s.cacheInvalidator == nil || tenantID == "" {
		return nil
	}
	if !paymentProcessed {
		return s.cacheInvalidator.GetBillingStatus(ctx, internalName, tenantID)
	}
	s.cacheInvalidator.InvalidateTenantCache(tenantID)
	freshCtx, cancel := context.WithTimeout(ctx, triggers.MediaAdmissionTimeout)
	defer cancel()
	return s.cacheInvalidator.GetBillingStatus(freshCtx, internalName, tenantID)
}

// refuseBlockedResolveReferrer reports whether the request's viewer Origin or
// Referer host is a blocklisted referrer host, refusing it the way USER_NEW
// would. A caller that did not receive the viewer's request sends no viewer
// headers, and the blocklist has nothing to match.
func (s *FoghornGRPCServer) refuseBlockedResolveReferrer(ctx context.Context, req *sharedpb.ViewerEndpointRequest, resolution *control.ContentResolution) bool {
	if s.localPlaybackPolicy == nil {
		return false
	}
	internalName := mist.ExtractInternalName(resolution.InternalName)
	viewer := &ipcpb.ViewerConnectTrigger{
		StreamName: internalName, SessionId: "resolve:" + req.GetContentId(), Host: req.GetViewerIp(),
		RequestUrl: "viewer://" + req.GetContentId(), Connector: triggers.ResolveConnector,
	}
	viewer.Origin, viewer.Referer = triggers.ResolveViewerHeaders(req.GetViewerOrigin(), req.GetViewerReferer())
	return s.localPlaybackPolicy.RefuseBlockedReferrer(ctx, internalName, resolution.TenantId, viewer)
}

func (s *FoghornGRPCServer) enforceResolvePlaybackPolicy(ctx context.Context, req *sharedpb.ViewerEndpointRequest, resolution *control.ContentResolution) error {
	if resolution.ContentType != "live" &&
		triggers.OperatorViewerGrantAllows(s.logger, req.GetViewerToken(), resolution.ArtifactHash, "resolve:"+req.GetContentId()) {
		return nil
	}
	policyInternalName := mist.ExtractInternalName(resolution.InternalName)
	viewer := triggers.ResolveViewerTrigger(req, policyInternalName, triggers.ResolveConnector)
	if s.localPlaybackPolicy != nil {
		decision, handled := s.localPlaybackPolicy.EvaluateLocalPlaybackPolicy(ctx, resolution.ContentId, policyInternalName, viewer)
		if handled {
			if decision != "true" {
				return status.Error(codes.PermissionDenied, "playback access denied")
			}
			return nil
		}
	}
	if control.CommodoreClient == nil {
		s.logger.WithFields(logging.Fields{
			"content_id": req.GetContentId(),
			"reason":     "policy-client-unavailable",
		}).Warn("Rejecting protected resolve request")
		return status.Error(codes.PermissionDenied, "playback access denied")
	}
	target := control.ResolvePlaybackPolicyTarget(ctx, resolution.ContentId, resolution.InternalName)
	policy, err := control.CommodoreClient.ResolvePlaybackPolicyForEnforcement(ctx, target.ContentID)
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"content_id": req.GetContentId(),
			"reason":     "policy-fetch-failed",
		}).Warn("Rejecting protected resolve request")
		return status.Error(codes.PermissionDenied, "playback access denied")
	}
	policyInternalName = mist.ExtractInternalName(target.InternalName)
	if policyInternalName == "" {
		policyInternalName = mist.ExtractInternalName(resolution.InternalName)
	}
	viewer.StreamName = policyInternalName
	recorder := s.signingKeyUse
	if recorder == nil {
		recorder = control.CommodoreClient
	}
	policyCtx := triggers.WithPlaybackPolicySource(ctx, triggers.PlaybackPolicySourceCommodore, 0)
	decision := triggers.EvaluatePlaybackPolicyWithRecorder(policyCtx, s.logger, policyInternalName, viewer, policy, recorder)
	if decision != "true" {
		return status.Error(codes.PermissionDenied, "playback access denied")
	}
	return nil
}

func (s *FoghornGRPCServer) resolveLiveViewerEndpoint(ctx context.Context, req *sharedpb.ViewerEndpointRequest, lat, lon float64, internalName, tenantID, streamID, originClusterID string, clusterPeers []*clusterpeerpb.TenantClusterPeer, activeIngestClusterID, officialClusterID string, allowPlatformShared bool) (*sharedpb.ViewerEndpointResponse, error) {
	start := time.Now()
	// A missing routing name is an identity failure, not a placement outage: no
	// destination anywhere can serve a stream that has no Mist name, so the
	// caller gets NotFound instead of a retryable Unavailable.
	if mist.ExtractInternalName(internalName) == "" {
		return nil, status.Error(codes.NotFound, "stream not found")
	}
	response, prepareErr := control.ResolvePreparedLiveViewerEndpoint(ctx, s.viewerPlacementPreparer, control.ViewerPlacementRequest{
		TenantID: tenantID, StreamID: streamID, InternalName: internalName, PlaybackID: req.ContentId,
		Protocol: req.GetProtocol(), Location: control.ViewerPlacementLocation(lat, lon),
	}, activeIngestClusterID)
	if prepareErr != nil {
		if errors.Is(prepareErr, control.ErrInvalidViewerProtocol) {
			return nil, status.Error(codes.InvalidArgument, prepareErr.Error())
		}
		if errors.Is(prepareErr, control.ErrPlaybackFormatNotOffered) {
			return nil, status.Error(codes.NotFound, control.ErrPlaybackFormatNotOffered.Error())
		}
		if errors.Is(prepareErr, control.ErrLiveSourceStarting) || errors.Is(prepareErr, control.ErrLiveSourceOffline) {
			control.LogLiveViewerNoPublisher(s.logger, "grpc", tenantID, internalName, logging.Fields{
				"internal_name": internalName, "tenant_id": tenantID,
			}, prepareErr)
		}
		if errors.Is(prepareErr, control.ErrLiveSourceStarting) {
			return nil, grpcutil.StreamStartingError(control.LiveSourceStartingRetryAfter)
		}
		if errors.Is(prepareErr, control.ErrLiveSourceOffline) {
			return nil, grpcutil.StreamOfflineError()
		}
		if control.ClassifyViewerPlacementError(prepareErr) == control.ViewerPlacementDenied {
			return nil, status.Errorf(codes.PermissionDenied, "viewer placement denied: %v", prepareErr)
		}
		return nil, status.Errorf(codes.Unavailable, "viewer placement unavailable: %v", prepareErr)
	}
	s.emitRoutingEvent(response.Primary, lat, lon, 0, 0, internalName, tenantID, streamID, "", originClusterID, float32(time.Since(start).Milliseconds()), 1, "grpc_resolve", "grpc")
	return response, nil
}

// viewerPlacementStatus reports a failed viewer preparation as a status the
// viewer acts on: a format no node offers is NotFound, a signed or policy refusal is PermissionDenied, a
// preparation that can succeed on retry is Unavailable, and anything else
// keeps its own status or becomes Internal.
func viewerPlacementStatus(err error) error {
	switch {
	case errors.Is(err, control.ErrPlaybackFormatNotOffered):
		return status.Error(codes.NotFound, control.ErrPlaybackFormatNotOffered.Error())
	case control.ClassifyViewerPlacementError(err) == control.ViewerPlacementDenied:
		return status.Errorf(codes.PermissionDenied, "viewer placement denied: %v", err)
	case control.ClassifyViewerPlacementError(err) == control.ViewerPlacementNotReady || errors.Is(err, balancer.ErrPlacementUnavailable):
		return status.Errorf(codes.Unavailable, "viewer placement unavailable: %v", err)
	}
	if _, isStatus := status.FromError(err); isStatus {
		return err
	}
	return status.Errorf(codes.Internal, "%v", err)
}

// resolveDVRViewerEndpoint routes DVR viewer requests by lifecycle:
// active recordings use live-style edge selection so any healthy edge
// can serve via Mist's PLAY_REWRITE → STREAM_SOURCE → DTSC pull path
// from the recording origin; finalized DVRs fall through to the warm-
// cache artifact routing used by clip/VOD.
//
// resolution.InternalName for a DVR artifact playbackID is already
// "dvr+<dvr_internal_name>" (set by control.ResolveStream); the edge's
// PLAY_REWRITE rewrites the public ID back to that stream name before
// STREAM_SOURCE fires.
//
// Fail-closed semantics for active DVR: when a recording is in flight
// but the recording-origin lookup is ambiguous or fails, we surface
// Unavailable rather than route through the archive/warm-cache lane.
// Archive routing would silently land viewers on nodes that don't own
// the live segments and produce stale playback.
func (s *FoghornGRPCServer) resolveDVRViewerEndpoint(ctx context.Context, req *sharedpb.ViewerEndpointRequest, lat, lon float64, resolution *control.ContentResolution) (*sharedpb.ViewerEndpointResponse, error) {
	dvrInternalName := mist.ExtractInternalName(resolution.InternalName)
	dispatch, derr := control.ResolveDVRViewerDispatch(ctx, resolution, s.federationClient, s.peerManager)
	if errors.Is(derr, control.ErrPlaybackContentNotFound) {
		s.logger.WithError(derr).WithFields(logging.Fields{
			"content_id":    req.GetContentId(),
			"internal_name": dvrInternalName,
		}).Info("DVR recording not found in its owning cell")
		return nil, status.Error(codes.NotFound, "DVR recording not found")
	}
	if derr != nil {
		s.logger.WithError(derr).WithFields(logging.Fields{
			"content_id":    req.GetContentId(),
			"internal_name": dvrInternalName,
		}).Warn("DVR dispatch lookup failed")
		// Don't silently downgrade to artifact routing — the dispatch
		// helper errors specifically on active-DVR ambiguity, which
		// must not be papered over with stale-segment fallback.
		return nil, status.Error(codes.Unavailable, "DVR routing unavailable")
	}
	if dispatch != nil && dispatch.Status != "" && control.IsActiveDVRStatus(dispatch.Status) {
		if dispatch.RecordingNode == "" {
			s.logger.WithFields(logging.Fields{
				"content_id":    req.GetContentId(),
				"internal_name": dvrInternalName,
				"status":        dispatch.Status,
			}).Warn("Active DVR has no resolvable recording origin; refusing to fall back to archive routing")
			return nil, status.Error(codes.Unavailable, "active DVR recording origin not yet registered; retry")
		}
		resp, err := control.ResolvePreparedDVRViewerEndpoint(ctx, s.viewerPlacementPreparer, resolution, req.GetProtocol(), control.ViewerPlacementLocation(lat, lon))
		if err != nil {
			return nil, viewerPlacementStatus(err)
		}
		// The live resolver labels metadata as live; rewrite to DVR
		// identity so clients see what they're actually playing.
		overrideActiveDVRMetadata(resp, dispatch)
		return resp, nil
	}
	if dispatch != nil && dispatch.Status == "deleted" {
		return nil, status.Error(codes.NotFound, "DVR recording not found")
	}
	latest, latestErr := s.latestPlayableChapterForDVR(ctx, dispatch)
	if latestErr != nil {
		s.logger.WithError(latestErr).WithFields(logging.Fields{
			"content_id":    req.GetContentId(),
			"internal_name": dvrInternalName,
		}).Warn("Stopped DVR: latest-chapter lookup failed")
		return nil, status.Error(codes.Unavailable, "DVR no longer active; chapter lookup failed")
	}
	if latest == "" {
		return nil, status.Error(codes.FailedPrecondition, "DVR is no longer active and has no playable chapters yet; query dvrChapters when finalization completes")
	}
	return s.ResolveViewerEndpoint(ctx, chapterViewerRequest(req, latest))
}

func chapterViewerRequest(req *sharedpb.ViewerEndpointRequest, playbackID string) *sharedpb.ViewerEndpointRequest {
	// Chapter indirection changes content identity, not the viewer's required
	// protocol, location or playback credentials.
	chapterReq := proto.CloneOf(req)
	chapterReq.ContentId = playbackID
	return chapterReq
}

// latestPlayableChapterForDVR returns the Commodore-minted public
// playback_id of the most-recent playable chapter for a stopped DVR.
// Returns "" with no error when no chapter has been dispatched yet.
func (s *FoghornGRPCServer) latestPlayableChapterForDVR(ctx context.Context, dispatch *control.DVRArtifactDispatch) (string, error) {
	if dispatch == nil || dispatch.DVRHash == "" {
		return "", nil
	}
	pid, err := foghorndb.New(s.db).LatestPlayableDVRChapterID(ctx, dispatch.DVRHash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !pid.Valid {
		return "", nil
	}
	return pid.String, nil
}

// overrideActiveDVRMetadata rewrites PlaybackMetadata produced by the
// live resolver so it reports the DVR identity that's actually being
// served. Without this clients see ContentType="live" for an active
// DVR endpoint and lose the rolling-window/seek semantics distinction.
func overrideActiveDVRMetadata(resp *sharedpb.ViewerEndpointResponse, dispatch *control.DVRArtifactDispatch) {
	if resp == nil || resp.Metadata == nil || dispatch == nil {
		return
	}
	resp.Metadata.ContentType = "dvr"
	resp.Metadata.Status = "recording"
	resp.Metadata.DvrStatus = "recording"
	// IsLive stays true: the surface is live-replayable. The status
	// field carries the distinction between "live" and "recording".
}

func (s *FoghornGRPCServer) resolveArtifactViewerEndpoint(ctx context.Context, req *sharedpb.ViewerEndpointRequest, lat, lon float64, resolution *control.ContentResolution) (*sharedpb.ViewerEndpointResponse, error) {
	start := time.Now()
	deps := &control.PlaybackDependencies{
		DB:                           s.db,
		LB:                           s.lb,
		GeoLat:                       lat,
		GeoLon:                       lon,
		FedClient:                    s.federationClient,
		PeerResolver:                 s.peerManager,
		LocalClusterID:               s.clusterID,
		RemoteArtifacts:              s.remoteArtifactLookup(),
		OfficialClusterID:            resolution.OfficialClusterID,
		AllowPlatformSharedPlayback:  resolution.AllowPlatformSharedPlayback,
		StoredMediaPlacement:         s.storedMediaPlacement,
		StoredMediaPreparer:          s.viewerPlacementPreparer,
		Protocol:                     req.GetProtocol(),
		StoredMediaPlacementRequired: s.storedMediaPlacementRequired,
	}

	var response *sharedpb.ViewerEndpointResponse
	var err error
	if resolution != nil && resolution.LocalAuthority {
		response, err = control.ResolveArtifactPlaybackWithIdentity(ctx, deps, req.ContentId, resolution.ArtifactPlaybackIdentity())
	} else {
		response, err = control.ResolveArtifactPlayback(ctx, deps, req.ContentId)
	}
	if err != nil {
		if errors.Is(err, control.ErrCrossClusterArtifactUnavailable) || errors.Is(err, control.ErrPlaybackContentNotReady) {
			// Fail-fast — peer origin hasn't pushed the artifact to S3
			// yet, or the artifact is still being produced. codes.Unavailable;
			// caller retries at the app layer.
			return nil, status.Error(codes.Unavailable, err.Error())
		}
		// A signed or policy refusal is reported as such; any other serving
		// placement failure is retryable and is not a missing artifact.
		if control.ClassifyViewerPlacementError(err) == control.ViewerPlacementDenied {
			return nil, status.Errorf(codes.PermissionDenied, "viewer placement denied: %v", err)
		}
		if errors.Is(err, control.ErrPlaybackFormatNotOffered) {
			return nil, status.Error(codes.NotFound, control.ErrPlaybackFormatNotOffered.Error())
		}
		if errors.Is(err, control.ErrStoredMediaPlacementUnavailable) || errors.Is(err, balancer.ErrPlacementUnavailable) ||
			control.ClassifyViewerPlacementError(err) == control.ViewerPlacementNotReady {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
		if errors.Is(err, control.ErrPlaybackContentFailed) {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		if errors.Is(err, control.ErrInvalidViewerProtocol) {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if errors.Is(err, control.ErrPlaybackContentNotFound) || strings.Contains(err.Error(), "not found") {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		if strings.Contains(err.Error(), "not available") || strings.Contains(err.Error(), "unknown") {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
		return nil, status.Errorf(codes.Internal, "%v", err)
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
		s.emitRoutingEvent(response.Primary, 0, 0, 0, 0, internalName, response.Metadata.GetTenantId(), response.Metadata.GetStreamId(), artifactHash, originClusterID, durationMs, candidatesCount, "grpc_resolve", "grpc")
	}

	return response, nil
}

func (s *FoghornGRPCServer) handleX402ViewerPayment(ctx context.Context, tenantID, resourcePath, paymentHeader, clientIP string) (bool, error) {
	if tenantID == "" || paymentHeader == "" || s.purserClient == nil {
		return false, nil
	}

	result, err := x402.SettleX402Payment(ctx, x402.SettlementOptions{
		PaymentHeader: paymentHeader,
		Resource:      resourcePath,
		AuthTenantID:  "",
		ClientIP:      clientIP,
		Purser:        s.purserClient,
		Commodore:     nil,
		Logger:        s.logger,
		Resolution: &x402.ResourceResolution{
			Resource: resourcePath,
			Kind:     x402.ResourceKindViewer,
			TenantID: tenantID,
			Resolved: true,
		},
	})

	if err != nil {
		return false, s.mapSettlementErrorToGRPC(ctx, tenantID, resourcePath, err)
	}

	if result == nil || result.Settle == nil || !result.Settle.Success {
		return false, s.paymentFailedError(ctx, tenantID, resourcePath, "payment settlement failed")
	}

	return true, nil
}

func (s *FoghornGRPCServer) mapSettlementErrorToGRPC(ctx context.Context, tenantID, resourcePath string, err *x402.SettlementError) error {
	switch err.Code {
	case x402.ErrInvalidPayment:
		return s.paymentFailedError(ctx, tenantID, resourcePath, err.Message)
	case x402.ErrBillingDetailsRequired:
		return s.billingDetailsRequiredError(err.Message)
	case x402.ErrAuthOnly:
		return s.paymentRequiredError(ctx, tenantID, resourcePath, "payment required - balance exhausted")
	case x402.ErrVerificationFailed:
		return s.paymentFailedError(ctx, tenantID, resourcePath, err.Message)
	case x402.ErrSettlementFailed:
		return s.paymentFailedError(ctx, tenantID, resourcePath, err.Message)
	default:
		return s.paymentFailedError(ctx, tenantID, resourcePath, err.Message)
	}
}

func (s *FoghornGRPCServer) billingDetailsRequiredError(message string) error {
	msg := strings.TrimSpace(message)
	if msg == "" {
		msg = "billing details required"
	}
	return status.Error(codes.FailedPrecondition, msg)
}

func (s *FoghornGRPCServer) paymentRequiredError(ctx context.Context, tenantID, resourcePath, message string) error {
	msg := strings.TrimSpace(message)
	if msg == "" {
		msg = "payment required"
	}
	st := status.New(codes.FailedPrecondition, msg)
	if s.purserClient != nil {
		reqs, err := s.purserClient.GetPaymentRequirements(ctx, tenantID, resourcePath)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to get x402 payment requirements")
		} else if reqs != nil {
			if stWith, err := st.WithDetails(reqs); err == nil {
				st = stWith
			}
		}
	}
	return st.Err()
}

func (s *FoghornGRPCServer) paymentFailedError(ctx context.Context, tenantID, resourcePath, message string) error {
	msg := strings.TrimSpace(message)
	if msg == "" {
		msg = "payment failed"
	}
	st := status.New(codes.FailedPrecondition, msg)
	if s.purserClient != nil {
		reqs, err := s.purserClient.GetPaymentRequirements(ctx, tenantID, resourcePath)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to get x402 payment requirements")
		} else if reqs != nil {
			if stWith, err := st.WithDetails(reqs); err == nil {
				st = stWith
			}
		}
	}
	return st.Err()
}

// VOD CONTROL SERVICE IMPLEMENTATION

// generateVodHash creates a unique hash for a VOD upload
func generateVodHash(tenantID, filename string, timestamp time.Time) string {
	data := fmt.Sprintf("%s:%s:%d", tenantID, filename, timestamp.UnixNano())
	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:])[:32] // 32 char hash like clips
}

// localBackendID fingerprints THIS cell's current local S3 store — the immutable backend a durable upload lands on — so
// backend ownership is recorded WHEN storage is assigned (invariant I2), derived from the store itself rather than the
// optional cleanup helper. Empty when no local store is wired or its concrete type exposes no descriptor.
func (s *FoghornGRPCServer) localBackendID() string {
	bd, ok := s.s3Client.(interface {
		BackendDescriptor() (bucket, endpoint, region, prefix string)
	})
	if !ok {
		return ""
	}
	bucket, endpoint, region, prefix := bd.BackendDescriptor()
	return control.BackendFingerprint("s3", bucket, endpoint, region, prefix)
}

// CreateVodUpload initiates a multipart upload and returns presigned URLs. It records the
// attempt in Foghorn's command ledger — 'accepted' before any fallible precheck and before
// the external S3 multipart create, then 'committed' atomically with the artifact row, or a
// deferred 'rejected' on any pre-commit exit. See docs/architecture/creation-saga.md.
func (s *FoghornGRPCServer) CreateVodUpload(ctx context.Context, req *sharedpb.CreateVodUploadRequest) (resp *sharedpb.CreateVodUploadResponse, err error) {
	var prog creationLedgerProgress
	defer func() {
		err = s.finalizeCreationCommand(req.GetRequestId(), req.GetTenantId(), "vod", req.GetVodHash(), &prog, err)
	}()
	resp, err = s.createVodUploadImpl(ctx, req, &prog)
	return resp, err
}

// existingVodUploadResult returns the idempotent CreateVodUpload response for a VOD
// artifact whose multipart already exists (a retry after a lost response), re-signing
// the EXISTING S3 multipart from its persisted s3_key + upload_id rather than creating a
// second one. found is false when no such artifact exists.
func (s *FoghornGRPCServer) existingVodUploadResult(ctx context.Context, tenantID, artifactHash, playbackID string, partSize int64) (resp *sharedpb.CreateVodUploadResponse, found bool, err error) {
	if tenantID == "" || artifactHash == "" {
		return nil, false, nil
	}
	existing, idErr := foghorndb.New(s.db).GetExistingVodUpload(ctx, foghorndb.GetExistingVodUploadParams{
		ArtifactHash: artifactHash, TenantID: tenantID,
	})
	if errors.Is(idErr, sql.ErrNoRows) {
		return nil, false, nil
	}
	if idErr != nil {
		return nil, false, status.Errorf(codes.Internal, "failed to check existing VOD upload: %v", idErr)
	}
	if s.s3Client == nil {
		return nil, false, status.Error(codes.FailedPrecondition, "S3 storage not configured")
	}
	// FENCE before re-signing: only re-issue presigned part URLs for a multipart this cell owns (recorded backend ==
	// local). Re-signing a foreign/unattributed upload would hand a client URLs against a store this cell must not write.
	if ownErr := artifacts.VerifyLocalMultipartOwnership(existing.BackendID, s.localBackendID()); ownErr != nil {
		return nil, false, status.Errorf(codes.Internal, "refusing to re-sign existing VOD upload: %v", ownErr)
	}
	reParts, reErr := s.s3Client.GeneratePresignedUploadParts(existing.S3Key.String, existing.S3UploadID.String, int(existing.TotalParts.Int32), 2*time.Hour)
	if reErr != nil {
		return nil, false, status.Errorf(codes.Internal, "failed to re-sign existing upload URLs: %v", reErr)
	}
	protoParts := make([]*sharedpb.VodUploadPart, len(reParts))
	for i, p := range reParts {
		protoParts[i] = &sharedpb.VodUploadPart{PartNumber: int32(p.PartNumber), PresignedUrl: p.PresignedURL}
	}
	return &sharedpb.CreateVodUploadResponse{
		UploadId:     existing.S3UploadID.String,
		ArtifactId:   artifactHash,
		ArtifactHash: artifactHash,
		PartSize:     partSize,
		Parts:        protoParts,
		ExpiresAt:    timestamppb.New(existing.UploadExpiresAt.Time),
		PlaybackId:   playbackID,
		KeepOriginal: proto.Bool(existing.KeepOriginal),
	}, true, nil
}

func (s *FoghornGRPCServer) createVodUploadImpl(ctx context.Context, req *sharedpb.CreateVodUploadRequest, prog *creationLedgerProgress) (*sharedpb.CreateVodUploadResponse, error) {
	if req.TenantId == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}
	if req.Filename == "" {
		return nil, status.Error(codes.InvalidArgument, "filename is required")
	}
	if err := vodupload.ValidateFilename(req.GetFilename()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if req.SizeBytes <= 0 {
		return nil, status.Error(codes.InvalidArgument, "size_bytes must be positive")
	}
	if req.GetInternalName() == "" {
		return nil, status.Error(codes.InvalidArgument, "internal_name is required")
	}
	// The durable creation ledger is keyed by (request_id, vod_hash). When request_id is set the
	// caller-minted vod_hash MUST accompany it: otherwise 'accepted' is recorded under the empty hash while
	// 'committed' keys on the hash Foghorn generates, so the commit CAS could never match and the artifact
	// transaction would always roll back. Commodore always sends both; enforce the contract.
	if req.GetRequestId() != "" && strings.TrimSpace(req.GetVodHash()) == "" {
		return nil, status.Error(codes.InvalidArgument, "vod_hash is required when request_id is set")
	}

	keepOriginal := req.GetKeepOriginal()
	existingChecked := false
	if keepOriginal {
		replay, checked, replayErr := s.replayVodOriginalUpload(ctx, req)
		if replayErr != nil {
			return nil, replayErr
		}
		if replay != nil {
			return replay, nil
		}
		existingChecked = checked

		if err := s.requireOriginalRetentionReady(ctx); err != nil {
			if status.Code(err) != codes.FailedPrecondition {
				return nil, err
			}
			keepOriginal = false
			s.logger.WithError(err).WithField("tenant_id", req.GetTenantId()).Info("Accepting upload without original retention while activation is unavailable")
		}
	}

	// Record 'accepted' in the durable command ledger (keyed by request_id + vod_hash)
	// BEFORE any fallible precheck and before the external S3 multipart create: a failure
	// past this point is a still-'accepted' row the deferred finalizer flips to 'rejected',
	// never an absent row the sweep polls forever. A failed durable write fails the RPC so
	// the client re-drives. See docs/architecture/creation-saga.md.
	acceptState, acceptErr := s.recordCreationCommandAcceptedDurable(ctx, req.GetRequestId(), req.GetTenantId(), "vod", req.GetVodHash(), prog)
	if acceptErr != nil {
		s.logger.WithError(acceptErr).WithField("vod_hash", req.GetVodHash()).Error("Failed to record accepted VOD creation command")
		if errors.Is(acceptErr, errCreationCommandIdentityMismatch) {
			return nil, status.Error(codes.FailedPrecondition, "request_id already used for a different artifact")
		}
		return nil, status.Errorf(codes.Unavailable, "failed to record VOD creation attempt: %v", acceptErr)
	}
	// A terminal retry must not resume the create's external work. 'rejected' is
	// definitive; 'committed' means the upload artifact + multipart already exist, so
	// short-circuit to the idempotent existing-artifact result (re-signing the EXISTING
	// multipart) without creating a second S3 upload.
	switch acceptState {
	case creationCommandRejected:
		return nil, status.Error(codes.FailedPrecondition, "VOD creation was terminally rejected")
	case creationCommandCommitted:
		partSize, _ := storage.CalculatePartSize(req.SizeBytes)
		resp, found, existErr := s.existingVodUploadResult(ctx, req.GetTenantId(), req.GetVodHash(), req.GetPlaybackId(), partSize)
		if existErr != nil {
			return nil, existErr
		}
		if !found {
			return nil, status.Error(codes.Internal, "committed VOD command has no artifact row")
		}
		s.logger.WithField("vod_hash", req.GetVodHash()).Info("CreateVodUpload retry of a committed create; returning existing multipart (idempotent)")
		return resp, nil
	}

	// Upload size is known up-front; reject when the upload would push the
	// tenant over their storage cap. See checkStorageEntitlement docs.
	if err := s.checkStorageEntitlement(ctx, req.TenantId, req.SizeBytes); err != nil {
		return nil, err
	}

	// The upload is stored on the cluster that accepted it (req.ClusterId, persisted as origin_cluster_id).
	if err := s.vodOriginStorage(ctx, req.GetTenantId(), req.GetClusterId()); err != nil {
		return nil, err
	}
	if s.s3Client == nil {
		return nil, status.Error(codes.FailedPrecondition, "S3 storage not configured")
	}

	// Use hash from Commodore if provided, otherwise generate
	// Commodore is authoritative for hash generation in production flows
	artifactHash := req.GetVodHash()
	if artifactHash == "" {
		artifactHash = generateVodHash(req.TenantId, req.Filename, time.Now())
	}

	// Calculate part size and count
	partSize, partCount := storage.CalculatePartSize(req.SizeBytes)

	// Idempotency: a retry after a lost response carries the SAME Commodore-minted
	// vod_hash (the artifact PK). If the artifact + its multipart metadata already
	// exist, re-sign the EXISTING S3 multipart upload and return it rather than
	// creating a second multipart/artifact/outbox event. Presigned URLs are
	// re-derived from the persisted s3_key + upload_id, so the retry response is
	// equivalent to the original.
	if req.GetVodHash() != "" && !existingChecked {
		resp, found, existErr := s.existingVodUploadResult(ctx, req.TenantId, artifactHash, req.GetPlaybackId(), partSize)
		if existErr != nil {
			return nil, existErr
		}
		if found {
			// The artifact + multipart already exist (a retry after a lost response).
			// Ensure this attempt's command row is 'committed' before returning success, so
			// a live artifact is never left behind a forever-'accepted' command the sweep
			// would poll as in-flight.
			if ensErr := s.ensureCreationCommandCommitted(ctx, req.GetRequestId(), req.GetTenantId(), "vod", artifactHash, prog); ensErr != nil {
				return nil, status.Errorf(codes.Unavailable, "failed to finalize VOD creation command: %v", ensErr)
			}
			s.logger.WithFields(logging.Fields{
				"artifact_hash": artifactHash,
				"upload_id":     resp.GetUploadId(),
			}).Info("CreateVodUpload is a retry for an existing upload; returning existing multipart (idempotent)")
			return resp, nil
		}
	}

	// Build S3 key
	s3Key := s.s3Client.BuildVodS3Key(req.TenantId, artifactHash, req.Filename)

	// Determine content type
	contentType := req.GetContentType()
	if contentType == "" {
		contentType = "video/mp4" // default
	}

	// Record backend ownership WHEN storage is assigned (invariant I2): fingerprint the local store the multipart
	// upload will land on BEFORE starting it, and fail closed if it cannot be attributed. We never begin an upload
	// whose bytes we could not later route or bill by recorded evidence — a fingerprint fault must not silently
	// degrade fresh data onto the legacy current-store fallback.
	backendID := s.localBackendID()
	if backendID == "" {
		return nil, status.Errorf(codes.Internal, "cannot create VOD upload: local backend fingerprint unavailable")
	}

	// Create S3 multipart upload
	uploadID, err := s.s3Client.CreateMultipartUpload(ctx, s3Key, contentType)
	if err != nil {
		s.logger.WithError(err).Error("Failed to create S3 multipart upload")
		return nil, status.Errorf(codes.Internal, "failed to create upload: %v", err)
	}

	// Generate presigned URLs for all parts (2 hour expiry)
	parts, err := s.s3Client.GeneratePresignedUploadParts(s3Key, uploadID, partCount, 2*time.Hour)
	if err != nil {
		// Abort the multipart upload since we can't generate URLs
		_ = s.s3Client.AbortMultipartUpload(ctx, s3Key, uploadID)
		s.logger.WithError(err).Error("Failed to generate presigned URLs")
		return nil, status.Errorf(codes.Internal, "failed to generate upload URLs: %v", err)
	}

	// Extract format from filename extension (e.g., "video.mp4" → "mp4")
	vodFormat := strings.TrimPrefix(filepath.Ext(req.Filename), ".")
	if vodFormat == "" {
		// Abort the upload - we need a file extension to determine format
		_ = s.s3Client.AbortMultipartUpload(ctx, s3Key, uploadID)
		return nil, status.Errorf(codes.InvalidArgument, "filename must have an extension to determine format")
	}

	// Store the artifact row, its VOD metadata, and the STATUS_REQUESTED lifecycle event in ONE
	// transaction (durable outbox). The S3 multipart upload was created above as an external side
	// effect; if this transaction fails we ABORT that upload so no orphaned multipart lingers, then
	// return an error — we never return success with half-written rows or a missing lifecycle event.
	// storage_cluster_id stays NULL: the bytes live on the origin cluster (req.ClusterId).
	// VOD system default is infinite (Mux / Cloudflare Stream baseline).
	// Commodore-supplied retention_days takes precedence; the tier cap
	// (0=uncapped on paid, finite on Free) clamps the result.
	vodRetentionUntil := resolveArtifactInitialRetention(ctx, s.purserClient, req.TenantId, req.RetentionDays, s.logger)
	uploadExpiresAt := time.Now().Add(2 * time.Hour)

	// The REQUESTED event MUST carry the tenant id: the outbox rejects an empty-tenant lifecycle
	// event (ErrLifecycleMissingTenant), which would roll this transaction back.
	vodData := &ipcpb.VodLifecycleData{
		Status:      ipcpb.VodLifecycleData_STATUS_REQUESTED,
		VodHash:     artifactHash,
		UploadId:    &uploadID,
		Filename:    &req.Filename,
		ContentType: &contentType,
		SizeBytes:   proto.Uint64(uint64(req.SizeBytes)),
		TenantId:    &req.TenantId,
		StartedAt:   proto.Int64(time.Now().Unix()),
	}
	if req.UserId != "" {
		vodData.UserId = &req.UserId
	}
	if cid := req.GetClusterId(); cid != "" {
		vodData.OriginClusterId = &cid
		vodData.ServingClusterId = &cid
	}

	if txErr := s.withArtifactLifecycleTx(ctx, func(tx *sql.Tx) error {
		queries := foghorndb.New(tx)
		if fenceErr := fenceStorageRecordReclaim(ctx, queries, req.TenantId, artifactHash); fenceErr != nil {
			return fenceErr
		}
		if execErr := queries.InsertUploadingVodArtifact(ctx, foghorndb.InsertUploadingVodArtifactParams{
			ArtifactHash: artifactHash, InternalName: sql.NullString{String: req.GetInternalName(), Valid: true},
			TenantID: req.TenantId, UserID: req.UserId, SizeBytes: sql.NullInt64{Int64: req.SizeBytes, Valid: true},
			S3Url: sql.NullString{String: s.s3Client.BuildS3URL(s3Key), Valid: true}, Format: sql.NullString{String: vodFormat, Valid: true},
			OriginClusterID: sql.NullString{String: req.GetClusterId(), Valid: true},
			RetentionUntil:  vodRetentionUntil, BackendID: sql.NullString{String: backendID, Valid: true},
		}); execErr != nil {
			return execErr
		}
		if execErr := queries.InsertVodMultipartMetadata(ctx, foghorndb.InsertVodMultipartMetadataParams{
			KeepOriginal: keepOriginal,
			ArtifactHash: artifactHash, Filename: sql.NullString{String: req.Filename, Valid: true},
			Title: sql.NullString{String: req.GetTitle(), Valid: true}, Description: sql.NullString{String: req.GetDescription(), Valid: true},
			ContentType: sql.NullString{String: contentType, Valid: true}, S3UploadID: sql.NullString{String: uploadID, Valid: true},
			S3Key: sql.NullString{String: s3Key, Valid: true}, UploadExpiresAt: sql.NullTime{Time: uploadExpiresAt, Valid: true},
			TotalParts: sql.NullInt32{Int32: int32(partCount), Valid: true},
		}); execErr != nil {
			return execErr
		}
		// Commit the command ledger in the SAME tx as the artifact row so the
		// 'committed' outcome is durable together with the VOD.
		if cmdErr := recordCreationCommandCommitted(ctx, tx, req.GetRequestId(), req.GetTenantId(), "vod", artifactHash); cmdErr != nil {
			return cmdErr
		}
		return artifactoutbox.EnqueueVodTransitionTx(ctx, tx, vodData, &publicv1.UploadCreated{
			Artifact:          artifactoutbox.UploadArtifact(artifactHash),
			Filename:          req.GetFilename(),
			ExpectedSizeBytes: req.GetSizeBytes(),
		}, requestedByActor(req.GetActor()))
	}); txErr != nil {
		if abortErr := s.s3Client.AbortMultipartUpload(ctx, s3Key, uploadID); abortErr != nil {
			s.logger.WithError(abortErr).WithField("upload_id", uploadID).Warn("Failed to abort multipart upload after create transaction failure")
		}
		s.logger.WithError(txErr).WithField("artifact_hash", artifactHash).Error("Failed to persist VOD upload create (artifact+metadata+requested event)")
		if errors.Is(txErr, errStorageReclaimPending) {
			return nil, errStorageReclaimPending
		}
		return nil, status.Error(codes.Internal, "failed to record upload")
	}
	// The artifact row and its 'committed' ledger row committed together; the deferred
	// finalizer must not now record a contradictory 'rejected'.
	prog.committed = true

	s.logger.WithFields(logging.Fields{
		"artifact_hash": artifactHash,
		"upload_id":     uploadID,
		"tenant_id":     req.TenantId,
		"filename":      req.Filename,
		"size_bytes":    req.SizeBytes,
		"part_count":    partCount,
		"part_size":     partSize,
	}).Info("Created VOD multipart upload")

	// The storage cluster is written to foghorn.artifacts (authoritative) at registration; the
	// artifact reconciler projects storage_cluster_id onto the Commodore catalog with its
	// revision guard, so no unguarded fire-and-forget projection is done here.

	// Convert storage.UploadPart to proto
	protoParts := make([]*sharedpb.VodUploadPart, len(parts))
	for i, p := range parts {
		protoParts[i] = &sharedpb.VodUploadPart{
			PartNumber:   int32(p.PartNumber),
			PresignedUrl: p.PresignedURL,
		}
	}

	return &sharedpb.CreateVodUploadResponse{
		UploadId:     uploadID,
		ArtifactId:   artifactHash,
		ArtifactHash: artifactHash,
		PartSize:     partSize,
		Parts:        protoParts,
		ExpiresAt:    timestamppb.New(uploadExpiresAt),
		PlaybackId:   req.GetPlaybackId(),
		KeepOriginal: proto.Bool(keepOriginal),
	}, nil
}

// GetVodUploadStatus reports server-authoritative state of an in-flight multipart upload.
// Used by the gateway/MCP and by the browser uploader's reload-recovery path to reconcile
// local state against what S3 has actually received.
func (s *FoghornGRPCServer) GetVodUploadStatus(ctx context.Context, req *sharedpb.GetVodUploadStatusRequest) (*sharedpb.GetVodUploadStatusResponse, error) {
	if req.TenantId == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}
	if req.UploadId == "" {
		return nil, status.Error(codes.InvalidArgument, "upload_id is required")
	}

	var uploadRow foghorndb.GetVodUploadStatusRowRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var readErr error
		uploadRow, readErr = foghorndb.New(s.db).GetVodUploadStatusRow(ctx, foghorndb.GetVodUploadStatusRowParams{
			S3UploadID: sql.NullString{String: req.UploadId, Valid: true}, TenantID: req.TenantId,
		})
		return readErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		// Wrong-tenant or missing upload — collapse both into NotFound to avoid existence leak.
		return nil, status.Error(codes.NotFound, "upload not found")
	} else if err != nil {
		s.logger.WithError(err).Error("Failed to load upload status")
		return nil, status.Error(codes.Internal, "failed to load upload status")
	}

	resp := &sharedpb.GetVodUploadStatusResponse{
		UploadId:     req.UploadId,
		State:        mapArtifactStatusToVodStatus(uploadRow.Status.String),
		ArtifactHash: uploadRow.ArtifactHash,
	}
	if uploadRow.ErrorMessage.Valid && uploadRow.ErrorMessage.String != "" {
		resp.LastErrorCode = vodUploadLastErrorCode(resp.State, uploadRow.ErrorMessage.String)
	}
	if uploadRow.RetentionUntil.Valid {
		resp.RetentionUntil = timestamppb.New(uploadRow.RetentionUntil.Time)
	}
	if uploadRow.UploadExpiresAt.Valid {
		resp.ExpiresAt = timestamppb.New(uploadRow.UploadExpiresAt.Time)
	}

	// Multipart-complete uploads report stored object metadata, not S3 part state.
	switch resp.State {
	case sharedpb.VodStatus_VOD_STATUS_PROCESSING,
		sharedpb.VodStatus_VOD_STATUS_READY,
		sharedpb.VodStatus_VOD_STATUS_FAILED,
		sharedpb.VodStatus_VOD_STATUS_DELETED:
		return resp, nil
	}

	// Expired session: report EXPIRED without paying for a ListParts call.
	if uploadRow.UploadExpiresAt.Valid && time.Now().After(uploadRow.UploadExpiresAt.Time) {
		resp.State = sharedpb.VodStatus_VOD_STATUS_EXPIRED
		resp.LastErrorCode = "upload_expired"
		return resp, nil
	}

	// Live session: reconcile against S3 — but only for a multipart THIS cell owns. ListUploadedParts is a multipart
	// S3 operation, so it goes through the same exact-identity fence: a foreign or unattributed row reports its DB
	// state without an S3 call rather than probing the current cell's store for parts it does not own.
	if s.s3Client == nil {
		return resp, nil
	}
	if ownErr := artifacts.VerifyLocalMultipartOwnership(uploadRow.BackendID, s.localBackendID()); ownErr != nil {
		// Not an RPC error: a foreign/unattributed upload is reported with its recorded DB state and no S3 probe, the
		// same graceful-degradation shape as a failed ListUploadedParts below.
		resp.LastErrorCode = "storage_not_owned"
		return resp, nil //nolint:nilerr // intentional: fence skips reconciliation, returns DB state without erroring
	}
	uploaded, err := s.s3Client.ListUploadedParts(ctx, uploadRow.S3Key, req.UploadId)
	if err != nil {
		s.logger.WithError(err).Warn("ListUploadedParts failed; returning state without reconciliation")
		resp.LastErrorCode = "storage_reconciliation_failed"
		return resp, nil
	}
	resp.UploadedParts = make([]*sharedpb.VodUploadedPart, 0, len(uploaded))
	for _, p := range uploaded {
		resp.UploadedParts = append(resp.UploadedParts, &sharedpb.VodUploadedPart{
			PartNumber: int32(p.PartNumber),
			Etag:       p.ETag,
			SizeBytes:  p.SizeBytes,
		})
	}
	if uploadRow.TotalParts.Valid {
		missing := storage.MissingPartNumbers(uploaded, int(uploadRow.TotalParts.Int32))
		resp.MissingParts = make([]int32, 0, len(missing))
		for _, m := range missing {
			resp.MissingParts = append(resp.MissingParts, int32(m))
		}
	}
	return resp, nil
}

// mapArtifactStatusToVodStatus maps the foghorn.artifacts.status string column to the
// VodStatus enum surfaced to clients. Unknown/empty maps to UNSPECIFIED.
func mapArtifactStatusToVodStatus(s string) sharedpb.VodStatus {
	switch s {
	case "uploading", "requested":
		return sharedpb.VodStatus_VOD_STATUS_UPLOADING
	case "processing":
		return sharedpb.VodStatus_VOD_STATUS_PROCESSING
	case "completed", "complete", "done", "ready", "synced":
		return sharedpb.VodStatus_VOD_STATUS_READY
	case "failed":
		return sharedpb.VodStatus_VOD_STATUS_FAILED
	case "deleted":
		return sharedpb.VodStatus_VOD_STATUS_DELETED
	default:
		return sharedpb.VodStatus_VOD_STATUS_UNSPECIFIED
	}
}

func vodUploadLastErrorCode(state sharedpb.VodStatus, errorMessage string) string {
	if errorMessage == "" {
		return ""
	}
	switch state {
	case sharedpb.VodStatus_VOD_STATUS_FAILED:
		return "processing_failed"
	case sharedpb.VodStatus_VOD_STATUS_DELETED:
		return "deleted"
	default:
		return "artifact_error"
	}
}

// isNoSuchUploadError reports whether an S3 error is a genuine, SDK-TYPED "the multipart upload id no
// longer exists" signal — a prior attempt already completed (or aborted) it. Classification is by TYPE,
// never by substring: the aws-sdk-go-v2 layer wraps the API error with %w, so a real NoSuchUpload is an
// *types.NoSuchUpload (which also satisfies smithy.APIError with code "NoSuchUpload"). An unrelated
// provider error (AccessDenied, NoSuchBucket, ...) whose message merely contains "does not exist" is NOT
// a gone upload and must not be mistaken for one — treating it as gone would falsely reconcile/converge.
func isNoSuchUploadError(err error) bool {
	if err == nil {
		return false
	}
	var noSuch *types.NoSuchUpload
	if errors.As(err, &noSuch) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode() == "NoSuchUpload"
	}
	return false
}

// s3CompletionClass classifies a CompleteMultipartUpload error so CompleteVodUpload can distinguish a
// definite failure from cases where the object may already be committed on S3.
type s3CompletionClass int

const (
	// s3CompletionDefiniteFailure: a permanent, client-side failure (e.g. 4xx AccessDenied / malformed
	// request). The object did not land, so marking the artifact 'failed' is safe.
	s3CompletionDefiniteFailure s3CompletionClass = iota
	// s3CompletionMaybeCompleted: NoSuchUpload — the multipart id is gone because a prior attempt
	// already completed (object present) or aborted (object absent) it. Probe Exists to decide.
	s3CompletionMaybeCompleted
	// s3CompletionAmbiguous: a transport/5xx failure (timeout, deadline, connection reset, HTTP 5xx).
	// S3 MAY have committed the object even though the client saw an error. Probe Exists; if that is
	// inconclusive (object absent or the probe itself errored) leave the row 'completing' for later
	// reconciliation rather than recording a false 'failed'.
	s3CompletionAmbiguous
)

// classifyS3CompletionError classifies a CompleteMultipartUpload error by TYPE (AWS SDK typed errors /
// transport error types), not by string matching, so an ambiguous transport or 5xx failure — which
// may have committed the object server-side — is never treated as a definite failure that would
// strand a completed object as a 'failed' artifact.
func classifyS3CompletionError(err error) s3CompletionClass {
	if err == nil {
		return s3CompletionDefiniteFailure
	}
	// NoSuchUpload (typed): the multipart id is gone (prior attempt completed or aborted it).
	if isNoSuchUploadError(err) {
		return s3CompletionMaybeCompleted
	}
	// Ambiguous transport failures: the request may have reached S3 and been applied before the client
	// saw the error.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return s3CompletionAmbiguous
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return s3CompletionAmbiguous
	}
	// Smithy typed API error: a 5xx server fault is ambiguous (the write may have landed); a 4xx client
	// fault is a definite, permanent failure.
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		if apiErr.ErrorFault() == smithy.FaultServer {
			return s3CompletionAmbiguous
		}
		return s3CompletionDefiniteFailure
	}
	// Opaque transport error with no typed signal (bare "connection reset" / "broken pipe" / EOF
	// strings some SDK/proxy layers surface): prefer leaving 'completing' over a false 'failed'.
	if isAmbiguousTransportError(err) {
		return s3CompletionAmbiguous
	}
	return s3CompletionDefiniteFailure
}

// isAmbiguousTransportError is the string-based fallback for transport failures that arrive without a
// typed net.Error / smithy.APIError signal. Conservative on purpose: a false ambiguous only delays a
// genuine failure until the recovery scan confirms the object absent, whereas a false definite-failure
// permanently strands an already-committed object.
func isAmbiguousTransportError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, frag := range []string{
		"connection reset",
		"connection refused",
		"broken pipe",
		"unexpected eof",
		"i/o timeout",
		"timeout",
		"deadline exceeded",
		"tls handshake",
		"no such host",
		"server closed",
		"reset by peer",
	} {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	return false
}

// vodPartsMatchContract reports whether the retry's part set is identical to the persisted completion
// contract's (same count, same {part_number, etag} pairs), independent of request ordering. A mismatch
// means the retry would complete a DIFFERENT multipart set than the first claim persisted.
func vodPartsMatchContract(reqParts []*sharedpb.VodCompletedPart, contractParts []jobs.VodCompletionPart) bool {
	if len(reqParts) != len(contractParts) {
		return false
	}
	sorted := make([]jobs.VodCompletionPart, len(reqParts))
	for i, p := range reqParts {
		sorted[i] = jobs.VodCompletionPart{PartNumber: p.PartNumber, ETag: p.Etag}
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].PartNumber < sorted[j].PartNumber })
	for i := range sorted {
		if sorted[i].PartNumber != contractParts[i].PartNumber || sorted[i].ETag != contractParts[i].ETag {
			return false
		}
	}
	return true
}

// dvrSendClass classifies a SendDVRStart error by whether it PROVES the node did not (and will not)
// record. The send is fire-and-forget over the control stream, so almost every error is ambiguous: the
// command may have been delivered and accepted before the transport error surfaced.
type dvrSendClass int

const (
	// dvrSendRecoverable: transport/timeout/unavailable/not-connected — the node MAY have accepted the
	// start. Leave the row 'starting' with its durable dvr_start_dispatch descriptor for the recovery
	// worker to reconcile (idempotent re-dispatch, or stop+finalize past the hard grace).
	dvrSendRecoverable dvrSendClass = iota
	// dvrSendDefinitiveReject: an explicit negative response (a client-error gRPC code) proving the node
	// rejected the command outright and is NOT recording — safe to terminalize immediately.
	dvrSendDefinitiveReject
)

// classifyDVRSendError maps a SendDVRStart error to its recovery class. Only an explicit client-error
// rejection is definitive; every transport/availability failure is recoverable (ambiguous delivery).
func classifyDVRSendError(err error) dvrSendClass {
	if err == nil {
		return dvrSendRecoverable
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.InvalidArgument, codes.FailedPrecondition, codes.NotFound, codes.PermissionDenied, codes.Unauthenticated:
			return dvrSendDefinitiveReject
		default:
			// Unavailable / DeadlineExceeded / Unknown / Canceled / Internal / etc.: ambiguous delivery.
			return dvrSendRecoverable
		}
	}
	// Untyped transport error: treat as ambiguous rather than strand a possibly-running recording.
	return dvrSendRecoverable
}

// CompleteVodUpload finalizes a multipart upload after all parts are uploaded
func (s *FoghornGRPCServer) CompleteVodUpload(ctx context.Context, req *sharedpb.CompleteVodUploadRequest) (*sharedpb.CompleteVodUploadResponse, error) {
	// NOTE: tenant_id validation happens at Commodore level (matches clips pattern)
	if req.UploadId == "" {
		return nil, status.Error(codes.InvalidArgument, "upload_id is required")
	}
	if partsErr := vodupload.ValidateProtoParts(req.Parts); partsErr != nil {
		return nil, status.Error(codes.InvalidArgument, partsErr.Error())
	}
	if s.s3Client == nil {
		return nil, status.Error(codes.FailedPrecondition, "S3 storage not configured")
	}

	// Look up the upload, accepting the in-flight 'uploading' state, the transient 'completing' claim,
	// and the already-advanced 'processing' state so a retry converges idempotently instead of
	// 404-ing or re-running multipart completion. tenant_id validation happens at Commodore level.
	var uploadRow foghorndb.GetCompletableVodUploadRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var readErr error
		uploadRow, readErr = foghorndb.New(s.db).GetCompletableVodUpload(ctx, foghorndb.GetCompletableVodUploadParams{
			S3UploadID: sql.NullString{String: req.UploadId, Valid: true}, TenantID: req.TenantId,
		})
		return readErr
	})

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "upload not found or already completed")
	} else if err != nil {
		s.logger.WithError(err).Error("Failed to fetch upload info")
		return nil, status.Error(codes.Internal, "failed to fetch upload info")
	}
	artifactHash, s3Key, artifactStatus := uploadRow.ArtifactHash, uploadRow.S3Key.String, uploadRow.Status.String
	sizeBytes, userID := uploadRow.SizeBytes, uploadRow.UserID

	// A retry that already advanced to 'processing' on a prior attempt converges here: the multipart
	// completion AND the durable transition both already happened, so return the asset without
	// re-running either. This is the idempotent no-op that prevents a NoSuchUpload-driven false
	// failure on the second call.
	if artifactStatus == "processing" {
		asset, lookupErr := s.lookupCompletedUploadAsset(artifactHash, false)
		if lookupErr != nil {
			s.logger.WithError(lookupErr).WithField("artifact_hash", artifactHash).Error("Failed to fetch already-processing asset on CompleteVodUpload retry")
			return &sharedpb.CompleteVodUploadResponse{Asset: &sharedpb.VodAssetInfo{
				ArtifactHash: artifactHash,
				Status:       sharedpb.VodStatus_VOD_STATUS_PROCESSING,
			}}, nil
		}
		return &sharedpb.CompleteVodUploadResponse{Asset: asset}, nil
	}

	// Build the durable multipart completion descriptor (s3 key, upload id, ordered parts) so the
	// completing-VOD recovery job can RETRY CompleteMultipartUpload after a crash that lands before the
	// call below. Parts are ordered by part number — the order S3 requires at completion.
	descriptorParts := make([]jobs.VodCompletionPart, len(req.Parts))
	for i, p := range req.Parts {
		descriptorParts[i] = jobs.VodCompletionPart{PartNumber: p.PartNumber, ETag: p.Etag}
	}
	sort.Slice(descriptorParts, func(i, j int) bool { return descriptorParts[i].PartNumber < descriptorParts[j].PartNumber })
	descriptorJSON, descriptorErr := json.Marshal(jobs.VodCompletionDescriptor{
		S3Key:    s3Key,
		UploadID: req.UploadId,
		Parts:    descriptorParts,
	})
	if descriptorErr != nil {
		s.logger.WithError(descriptorErr).WithField("artifact_hash", artifactHash).Error("Failed to encode VOD completion descriptor")
		return nil, status.Error(codes.Internal, "failed to encode upload completion descriptor")
	}

	// Claim the upload for completion AND persist the processing spec + full multipart completion
	// descriptor ATOMICALLY, in ONE transaction, BEFORE the external CompleteMultipartUpload call. Fail
	// closed: if the spec/descriptor write fails the whole tx rolls back and the claim does NOT happen, so
	// a row is NEVER left 'completing' without the persisted spec+descriptor the recovery job needs to
	// reproduce the requested outputs and retry completion. The claim is guarded on the still-'uploading'
	// state AND the matching s3_upload_id (RowsAffected). A row already 'completing' (a prior attempt that
	// crashed after this atomic claim) skips the claim and reconciles below.
	if artifactStatus == "uploading" {
		claimed := false
		claimErr := s.withArtifactLifecycleTx(ctx, func(tx *sql.Tx) error {
			queries := foghorndb.New(tx)
			affected, execErr := queries.ClaimVodCompletion(ctx, foghorndb.ClaimVodCompletionParams{
				ArtifactHash: artifactHash, TenantID: req.TenantId,
				S3UploadID: sql.NullString{String: req.UploadId, Valid: true},
			})
			if execErr != nil {
				return execErr
			}
			if affected == 0 {
				// A concurrent caller claimed/advanced/aborted this upload; commit an empty tx and skip persist.
				claimed = false
				return nil
			}
			// COALESCE preserves a spec captured by a prior attempt when a retry arrives without one.
			if persistErr := queries.PersistVodCompletionContract(ctx, foghorndb.PersistVodCompletionContractParams{
				ProcessesJson: req.GetProcessesJson(), CompletionDescriptor: string(descriptorJSON), ArtifactHash: artifactHash,
				S3UploadID: sql.NullString{String: req.UploadId, Valid: true},
			}); persistErr != nil {
				return persistErr
			}
			claimed = true
			return nil
		})
		if claimErr != nil {
			s.logger.WithError(claimErr).WithField("artifact_hash", artifactHash).Error("Failed to atomically claim VOD upload and persist completion descriptor")
			return nil, status.Error(codes.Internal, "failed to claim upload for completion")
		}
		if !claimed {
			// The claim matched no row (concurrent claim/advance/abort). Since the claim failed closed, the
			// descriptor was NOT persisted for us either — do not proceed to complete.
			return nil, status.Error(codes.FailedPrecondition, "upload already being completed or no longer pending")
		}
	}

	// The row is now claimed ('completing'), which means the durable completion contract — the multipart
	// upload id, the ordered part set, and the requested processing spec — is persisted on vod_metadata.
	// Load it and treat it as AUTHORITATIVE for the rest of this call. Only the first claim (from
	// 'uploading') wrote the contract; a retry that arrives while the row is already 'completing' MUST
	// converge the SAME multipart part set and dispatch the SAME requested outputs the first claim
	// persisted — never the retry request's parts/spec, which a concurrent or stale caller could have
	// diverged into a DIFFERENT object or output set.
	contractRow, scanErr := foghorndb.New(s.db).GetVodCompletionContract(ctx, artifactHash)
	if scanErr != nil {
		s.logger.WithError(scanErr).WithField("artifact_hash", artifactHash).Error("Failed to load persisted VOD completion contract")
		return nil, status.Error(codes.Internal, "failed to load upload completion contract")
	}
	persistedDescriptorJSON, authoritativeProcessesJSON, recordedBackendID := contractRow.CompletionDescriptor, contractRow.ProcessesJson, contractRow.BackendID
	var contract jobs.VodCompletionDescriptor
	if persistedDescriptorJSON == "" || json.Unmarshal([]byte(persistedDescriptorJSON), &contract) != nil || contract.UploadID == "" || len(contract.Parts) == 0 {
		// A claimed row must carry a decodable descriptor; without it we cannot safely complete a
		// deterministic part set, so fail rather than fall back to the retry request's parts.
		s.logger.WithField("artifact_hash", artifactHash).Error("Claimed VOD upload has no usable completion contract")
		return nil, status.Error(codes.Internal, "upload completion contract missing or unusable")
	}

	// FENCE on the backend identity recorded when the upload was CREATED (invariant I2): completion may proceed only if
	// the recorded backend_id EXACTLY equals this cell's local store — not merely that it is non-empty. A foreign or
	// unattributed row is refused BEFORE the irreversible S3 completion, so it is never finalized on the current store
	// (which cleanup would then correctly refuse to delete, leaking the object). Same shared fence as abort/recovery.
	if ownErr := artifacts.VerifyLocalMultipartOwnership(recordedBackendID, s.localBackendID()); ownErr != nil {
		s.logger.WithError(ownErr).WithField("artifact_hash", artifactHash).Error("VOD completion refused: recorded backend is not this cell's store")
		return nil, status.Errorf(codes.Internal, "refusing to complete VOD upload: %v", ownErr)
	}

	// Multipart identity must match; processing intent stays at the first claim even if
	// the account's inherited policy changes before a completion retry.
	if req.UploadId != contract.UploadID || !vodPartsMatchContract(req.Parts, contract.Parts) {
		s.logger.WithFields(logging.Fields{
			"artifact_hash":      artifactHash,
			"req_upload_id":      req.UploadId,
			"contract_upload_id": contract.UploadID,
		}).Warn("CompleteVodUpload retry diverges from persisted completion contract; rejecting")
		return nil, status.Error(codes.FailedPrecondition, "upload completion request does not match the persisted completion contract")
	}
	if reqSpec := req.GetProcessesJson(); reqSpec != "" && authoritativeProcessesJSON != "" && reqSpec != authoritativeProcessesJSON {
		s.logger.WithField("artifact_hash", artifactHash).Info("CompleteVodUpload retry keeps the persisted processing policy")
	}

	// Convert the CONTRACT's parts (already ordered by part number at persist time) to storage parts, so
	// completion always converges the persisted multipart set regardless of the retry request's ordering.
	storageParts := make([]storage.CompletedPart, len(contract.Parts))
	for i, p := range contract.Parts {
		storageParts[i] = storage.CompletedPart{
			PartNumber: int(p.PartNumber),
			ETag:       p.ETag,
		}
	}

	// Complete the S3 multipart upload. Classify any error by TYPE (classifyS3CompletionError):
	//   - NoSuchUpload: a prior attempt completed (object present) or aborted (object absent) it.
	//   - Ambiguous (timeout / connection reset / 5xx): S3 MAY have committed the object anyway.
	// For BOTH we probe Exists before deciding, so we never record 'failed' for an object that landed:
	//   * object present               -> converge to 'processing' (idempotent, no re-completion)
	//   * object absent + definite fail -> mark 'failed'
	//   * object absent + local attempt timeout -> retry the persisted contract once
	//   * unresolved completion -> leave 'completing' for recovery, never 'failed'.
	// Reserve part of the RPC for HEAD and the guarded database transition.
	budget := 30 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline))
	}
	for attempt := 1; ; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, status.FromContextError(ctxErr).Err()
		}
		attemptCtx, cancel := context.WithTimeout(ctx, budget/3)
		completeErr := s.s3Client.CompleteMultipartUpload(attemptCtx, s3Key, contract.UploadID, storageParts)
		timedOut := errors.Is(attemptCtx.Err(), context.DeadlineExceeded)
		cancel()
		if completeErr == nil {
			break
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, status.FromContextError(ctxErr).Err()
		}
		completionClass := classifyS3CompletionError(completeErr)
		// Once a completion timed out even a subsequent NoSuchUpload may
		// mean the first write won but the object is not yet visible.
		if timedOut || attempt > 1 {
			completionClass = s3CompletionAmbiguous
		}
		if completionClass != s3CompletionDefiniteFailure {
			probeCtx, cancelProbe := context.WithTimeout(ctx, budget/10)
			exists, existsErr := s.s3Client.Exists(probeCtx, s3Key)
			cancelProbe()
			if existsErr != nil {
				// Can't determine whether the object landed; leave the row 'completing' for a later
				// retry rather than recording a false failure OR a false success.
				s.logger.WithError(existsErr).WithFields(logging.Fields{
					"artifact_hash":    artifactHash,
					"upload_id":        req.UploadId,
					"s3_key":           s3Key,
					"completion_class": completionClass,
				}).Error("VOD completion errored and object-existence check failed; leaving 'completing' for reconciliation")
				return nil, status.Errorf(codes.Internal, "failed to reconcile upload completion: %v", existsErr)
			}
			if exists {
				// The final object is present (a prior attempt completed it, or an ambiguous transport
				// error masked a server-side success). Do NOT re-complete — converge idempotently.
				s.logger.WithFields(logging.Fields{
					"artifact_hash":    artifactHash,
					"upload_id":        req.UploadId,
					"s3_key":           s3Key,
					"completion_class": completionClass,
				}).Info("VOD object present despite completion error; converging to processing")
				break
			}
			if completionClass == s3CompletionMaybeCompleted {
				// A missing multipart ID cannot be replayed. The size check
				// below keeps an absent object pending for reconciliation.
				break
			}
			if timedOut && attempt == 1 {
				s.logger.WithError(completeErr).WithField("artifact_hash", artifactHash).
					Warn("VOD completion timed out and object is absent; retrying the persisted multipart contract")
				continue
			}
			// Object absent AND the error was ambiguous: S3 may still be finalizing, or the write
			// never landed. Do NOT mark 'failed' — leave 'completing' for the recovery scan to
			// converge (if the object appears) or fail after a grace period.
			s.logger.WithError(completeErr).WithFields(logging.Fields{
				"artifact_hash": artifactHash,
				"upload_id":     req.UploadId,
				"s3_key":        s3Key,
			}).Error("Ambiguous VOD completion error and object absent; leaving 'completing' for reconciliation")
			return nil, status.Errorf(codes.Internal, "ambiguous upload completion; left for reconciliation: %v", completeErr)
		}
		s.logger.WithError(completeErr).Error("Failed to complete S3 multipart upload")
		// Commit the FAILED status and its lifecycle event in ONE transaction (durable outbox), so
		// the failure history can't be lost by a nil client, a crash, or a fire-and-forget enqueue.
		errMsg := fmt.Sprintf("S3 upload failed: %v", completeErr)
		vodData := &ipcpb.VodLifecycleData{
			Status:      ipcpb.VodLifecycleData_STATUS_FAILED,
			VodHash:     artifactHash,
			UploadId:    &req.UploadId,
			Error:       &errMsg,
			TenantId:    &req.TenantId,
			CompletedAt: proto.Int64(time.Now().Unix()),
		}
		if userID.Valid && userID.String != "" {
			vodData.UserId = &userID.String
		}
		if sizeBytes.Valid && sizeBytes.Int64 > 0 {
			vodData.SizeBytes = proto.Uint64(uint64(sizeBytes.Int64))
		}
		if txErr := s.withArtifactLifecycleTx(ctx, func(tx *sql.Tx) error {
			// Tenant-scoped + guarded: only a still-in-flight upload (uploading/completing)
			// transitions to failed. A concurrent abort/delete (status='deleted'), a completion
			// that already won (ready), or an already-advanced 'processing' row must NOT be flipped
			// back to failed, and no FAILED event is emitted if no row moved.
			affected, execErr := foghorndb.New(tx).FailVodCompletion(ctx, foghorndb.FailVodCompletionParams{
				ErrorMessage: sql.NullString{String: errMsg, Valid: true}, ArtifactHash: artifactHash, TenantID: req.TenantId,
			})
			if execErr != nil {
				return execErr
			}
			if affected == 0 {
				return nil // no valid transition — don't emit a false FAILED
			}
			return artifactoutbox.EnqueueVodTransitionTx(ctx, tx, vodData, &publicv1.UploadFailed{
				Artifact: artifactoutbox.UploadArtifact(artifactHash),
				Reason:   publicv1.MediaFailureReason_MEDIA_FAILURE_REASON_STORAGE_FAILED,
			})
		}); txErr != nil {
			s.logger.WithError(txErr).WithField("artifact_hash", artifactHash).Error("Failed to commit VOD upload failure state+event")
		}
		return nil, status.Errorf(codes.Internal, "failed to complete upload: %v", completeErr)
	}

	// The assembled object must be the size the upload declared. Part ETags only prove each part arrived
	// as sent, so a part that carried fewer bytes than planned completes cleanly into a short object that
	// processing can never read. A HEAD that cannot answer leaves the row 'completing' for a retry or the
	// completing-VOD recovery job, which run this same check.
	stored, headErr := jobs.CheckCompletedVodObject(ctx, s.s3Client, s3Key, sizeBytes.Int64)
	if headErr != nil || !stored.Present {
		s.logger.WithError(headErr).WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"upload_id":     req.UploadId,
			"s3_key":        s3Key,
		}).Warn("Completed VOD object could not be verified; leaving 'completing' for reconciliation")
		return nil, status.Error(codes.Unavailable, "uploaded object could not be verified yet; retry completion")
	}
	if stored.SizeMismatch {
		failure := jobs.VodSizeMismatchFailure{
			ArtifactHash: artifactHash, TenantID: req.TenantId, UploadID: req.UploadId, UserID: userID.String,
			StoredBytes: stored.StoredBytes, DeclaredBytes: sizeBytes.Int64,
		}
		reason := jobs.VodSizeMismatchMessage(failure.StoredBytes, failure.DeclaredBytes)
		s.logger.WithFields(logging.Fields{
			"artifact_hash":  artifactHash,
			"upload_id":      req.UploadId,
			"tenant_id":      req.TenantId,
			"stored_bytes":   failure.StoredBytes,
			"declared_bytes": failure.DeclaredBytes,
		}).Warn("VOD upload failed: stored object size differs from declared size")
		if txErr := s.withArtifactLifecycleTx(ctx, func(tx *sql.Tx) error {
			_, failErr := jobs.FailVodSizeMismatchTx(ctx, tx, failure)
			return failErr
		}); txErr != nil {
			s.logger.WithError(txErr).WithField("artifact_hash", artifactHash).Error("Failed to commit VOD size-mismatch failure state+event")
			return nil, status.Errorf(codes.Internal, "failed to record upload failure: %v", txErr)
		}
		// The catalog shows the upload failed only once the artifact reconciler
		// projects it; kick it now rather than leave it processing until the
		// next unrelated pass.
		control.NotifyCatalogDirty()
		return nil, status.Error(codes.InvalidArgument, reason)
	}

	// Advance the upload to 'processing' and record the PROCESSING lifecycle event in ONE
	// transaction (durable outbox, tenant-scoped), so the state change and its event commit
	// atomically. The outbox worker — not decklogClient — owns Decklog delivery.
	s3URL := s.s3Client.BuildS3URL(s3Key)
	processingData := &ipcpb.VodLifecycleData{
		Status:      ipcpb.VodLifecycleData_STATUS_PROCESSING,
		VodHash:     artifactHash,
		UploadId:    &req.UploadId,
		S3Url:       &s3URL,
		TenantId:    &req.TenantId,
		CompletedAt: proto.Int64(time.Now().Unix()),
	}
	if userID.Valid && userID.String != "" {
		processingData.UserId = &userID.String
	}
	if sizeBytes.Valid && sizeBytes.Int64 > 0 {
		processingData.SizeBytes = proto.Uint64(uint64(sizeBytes.Int64))
	}
	// Guarded + tenant-scoped: only a row we successfully CLAIMED ('completing') under THIS multipart
	// upload id may advance to 'processing'. A concurrent abort/delete (or a mismatched upload id)
	// leaves 0 rows affected, so we must NOT dispatch processing or overwrite a terminal state.
	noTransition := false
	if txErr := s.withArtifactLifecycleTx(ctx, func(tx *sql.Tx) error {
		noTransition = false
		affected, execErr := foghorndb.New(tx).AdvanceVodToProcessing(ctx, foghorndb.AdvanceVodToProcessingParams{
			S3Url: sql.NullString{String: s3URL, Valid: true}, ArtifactHash: artifactHash, TenantID: req.TenantId,
			S3UploadID: sql.NullString{String: contract.UploadID, Valid: true},
		})
		if execErr != nil {
			return execErr
		}
		if affected == 0 {
			noTransition = true
			return nil // nothing valid to transition — commit an empty tx, emit no event
		}
		// Insert the processing job on THIS transaction so the 'completing'->'processing' state, its
		// PROCESSING lifecycle event, and the job that actually drives processing commit together or
		// not at all. A job-insert failure rolls back the transition and the event, so the row can
		// never end up 'processing' with no job (which the scanner — selecting only 'completing' —
		// would never revisit). InsertProcessingJobWithSourceParamsTx composes with the outer tx via a
		// transaction-scoped advisory lock and dedups to any existing active job for idempotent retries.
		if _, jobErr := jobs.InsertProcessingJobWithSourceParamsTx(ctx, tx, req.TenantId, artifactHash, "process", nil, authoritativeProcessesJSON, "", nil, ""); jobErr != nil {
			return jobErr
		}
		return artifactoutbox.EnqueueVodTransitionTx(ctx, tx, processingData, &publicv1.UploadCompleted{
			Artifact:  artifactoutbox.UploadArtifact(artifactHash),
			SizeBytes: sizeBytes.Int64,
		}, requestedByActor(req.GetActor()))
	}); txErr != nil {
		// DIVERGENCE: the S3 multipart upload is complete (fresh completion or reconciled via Exists),
		// but the durable 'processing' transition + event + job did NOT commit. The row stays
		// 'completing', so a retry re-enters this RPC and converges. Surface the error at ERROR with
		// enough identity to reconcile (S3 done, PG not) instead of silently dispatching processing.
		s.logger.WithError(txErr).WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"upload_id":     req.UploadId,
			"tenant_id":     req.TenantId,
			"s3_key":        s3Key,
		}).Error("VOD S3 upload completed but processing state+event failed to commit; reconcile needed")
		return nil, status.Errorf(codes.Internal, "upload completed in storage but failed to record processing state: %v", txErr)
	}
	if noTransition {
		// The claimed row left 'completing' under us. If a concurrent caller already advanced it to
		// 'processing', converge idempotently and return the asset; otherwise a concurrent
		// abort/delete moved it terminal — do not resurrect it back to 'processing'.
		curStatus, statusErr := foghorndb.New(s.db).GetArtifactStatusForTenant(ctx, foghorndb.GetArtifactStatusForTenantParams{
			ArtifactHash: artifactHash, TenantID: req.TenantId,
		})
		if statusErr == nil && curStatus.String == "processing" {
			s.logger.WithFields(logging.Fields{
				"artifact_hash": artifactHash,
				"upload_id":     req.UploadId,
				"tenant_id":     req.TenantId,
			}).Info("VOD upload already advanced to processing by a concurrent completion; converging")
			asset, lookupErr := s.lookupCompletedUploadAsset(artifactHash, false)
			if lookupErr != nil {
				// State is known-good (row is 'processing'); a failed asset re-read still returns the
				// durable PROCESSING status rather than a spurious error.
				s.logger.WithError(lookupErr).WithField("artifact_hash", artifactHash).Warn("Converged VOD upload to processing but asset re-read failed; returning PROCESSING")
				return &sharedpb.CompleteVodUploadResponse{Asset: &sharedpb.VodAssetInfo{
					ArtifactHash: artifactHash,
					Status:       sharedpb.VodStatus_VOD_STATUS_PROCESSING,
				}}, nil
			}
			return &sharedpb.CompleteVodUploadResponse{Asset: asset}, nil
		}
		s.logger.WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"upload_id":     req.UploadId,
			"tenant_id":     req.TenantId,
		}).Warn("VOD upload no longer pending under this upload id; skipping processing dispatch")
		return nil, status.Error(codes.FailedPrecondition, "upload already aborted, deleted, or completed")
	}

	// The durable transition, its PROCESSING event, AND the processing job all committed in the tx
	// above. The ...Tx job insert intentionally does not notify (the row is not durable until commit),
	// so this is the notify site that wakes local dispatchers.
	jobs.NotifyProcessingJobQueued()

	s.logger.WithFields(logging.Fields{
		"artifact_hash": artifactHash,
		"upload_id":     req.UploadId,
		"tenant_id":     req.TenantId,
		"parts":         len(req.Parts),
	}).Info("Completed VOD multipart upload, starting processing")

	// Fetch and return the asset. The processing job committed atomically with the 'processing'
	// transition above, so there is no "processing without a job" failure mode to reflect here.
	asset, err := s.lookupCompletedUploadAsset(artifactHash, false)
	if err != nil {
		s.logger.WithError(err).Error("Failed to fetch asset after upload completion")
		return &sharedpb.CompleteVodUploadResponse{Asset: &sharedpb.VodAssetInfo{
			ArtifactHash: artifactHash,
			Status:       sharedpb.VodStatus_VOD_STATUS_PROCESSING,
		}}, nil
	}

	return &sharedpb.CompleteVodUploadResponse{Asset: asset}, nil
}

// AbortVodUpload cancels an in-progress multipart upload
func (s *FoghornGRPCServer) AbortVodUpload(ctx context.Context, req *sharedpb.AbortVodUploadRequest) (*sharedpb.AbortVodUploadResponse, error) {
	// NOTE: tenant_id validation happens at Commodore level (matches clips pattern)
	if req.UploadId == "" {
		return nil, status.Error(codes.InvalidArgument, "upload_id is required")
	}
	if s.s3Client == nil {
		return nil, status.Error(codes.FailedPrecondition, "S3 storage not configured")
	}

	// Get artifact info by upload_id
	// NOTE: tenant_id validation happens at Commodore level (matches clips pattern)
	var abortRow foghorndb.GetAbortableVodUploadRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var readErr error
		abortRow, readErr = foghorndb.New(s.db).GetAbortableVodUpload(ctx, foghorndb.GetAbortableVodUploadParams{
			S3UploadID: sql.NullString{String: req.UploadId, Valid: true}, TenantID: req.TenantId,
		})
		return readErr
	})

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "upload not found or already completed")
	} else if err != nil {
		s.logger.WithError(err).Error("Failed to fetch upload info")
		return nil, status.Error(codes.Internal, "failed to fetch upload info")
	}
	artifactHash, s3Key, userID, recordedBackendID := abortRow.ArtifactHash, abortRow.S3Key.String, abortRow.UserID, abortRow.BackendID

	// FENCE before claiming/aborting: only tear down a multipart this cell owns (recorded backend == local). A
	// foreign/unattributed row is refused with zero S3 calls, so this cell never aborts an upload on another backend.
	if ownErr := artifacts.VerifyLocalMultipartOwnership(recordedBackendID, s.localBackendID()); ownErr != nil {
		s.logger.WithError(ownErr).WithField("artifact_hash", artifactHash).Error("VOD abort refused: recorded backend is not this cell's store")
		return nil, status.Errorf(codes.FailedPrecondition, "refusing to abort VOD upload: %v", ownErr)
	}

	// Claim ownership of the abort with a GUARDED transition 'uploading'->'aborting' (tenant-scoped,
	// RowsAffected checked) BEFORE any S3 call. If this matches 0 rows a concurrent completion (or another
	// abort) already moved the row out of 'uploading'; we MUST NOT destroy the multipart upload — return
	// honestly and leave S3 untouched. Only the winner of this claim may abort the S3 upload. vod_metadata
	// (with s3_key + s3_upload_id) is left intact until the abort finishes so jobs.AbortingVodRecoveryJob
	// can converge an interrupted abort from the durable 'aborting' row.
	claimed, claimErr := foghorndb.New(s.db).ClaimVodAbort(ctx, foghorndb.ClaimVodAbortParams{
		ArtifactHash: artifactHash, TenantID: req.TenantId,
	})
	if claimErr != nil {
		s.logger.WithError(claimErr).WithField("artifact_hash", artifactHash).Error("Failed to claim VOD upload abort; not touching S3")
		return nil, status.Error(codes.Internal, "failed to claim upload abort")
	}
	if claimed == 0 {
		// A concurrent completion or abort already moved the row off 'uploading'; the winner owns the
		// multipart upload. Do NOT call AbortMultipartUpload — leave S3 untouched.
		s.logger.WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"upload_id":     req.UploadId,
			"tenant_id":     req.TenantId,
		}).Info("VOD upload abort raced a concurrent completion/abort; leaving S3 untouched")
		return nil, status.Error(codes.FailedPrecondition, "upload is no longer in 'uploading' state; abort raced a concurrent completion")
	}

	// We own the abort ('aborting' claimed). Destroy the S3 multipart upload idempotently: a NoSuchUpload
	// / already-aborted result means a prior attempt already tore it down and is success. Any other error
	// leaves the row 'aborting' for jobs.AbortingVodRecoveryJob to re-run — do not delete metadata or emit
	// DELETED yet.
	if abortErr := s.s3Client.AbortMultipartUpload(ctx, s3Key, req.UploadId); abortErr != nil && !isNoSuchUploadError(abortErr) {
		s.logger.WithError(abortErr).WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"upload_id":     req.UploadId,
			"s3_key":        s3Key,
		}).Warn("Failed to abort S3 multipart upload; leaving 'aborting' for recovery")
		return nil, status.Error(codes.Internal, "failed to abort S3 multipart upload; left for recovery")
	}

	// S3 upload destroyed (or already gone). Transition 'aborting'->'deleted', delete metadata, and record
	// the DELETED lifecycle event in ONE transaction (durable outbox). The guard on status='aborting'
	// makes this idempotent against jobs.AbortingVodRecoveryJob running the same convergence.
	vodData := &ipcpb.VodLifecycleData{
		Status:      ipcpb.VodLifecycleData_STATUS_DELETED,
		VodHash:     artifactHash,
		UploadId:    &req.UploadId,
		TenantId:    &req.TenantId,
		CompletedAt: proto.Int64(time.Now().Unix()),
	}
	if userID.Valid && userID.String != "" {
		vodData.UserId = &userID.String
	}
	if err = s.withArtifactLifecycleTx(ctx, func(tx *sql.Tx) error {
		queries := foghorndb.New(tx)
		affected, execErr := queries.FinalizeVodAbort(ctx, foghorndb.FinalizeVodAbortParams{
			ArtifactHash: artifactHash, TenantID: req.TenantId,
		})
		if execErr != nil {
			return execErr
		}
		if affected == 0 {
			return nil // the recovery worker already converged this 'aborting' row
		}
		if execErr := queries.DeleteVodMetadata(ctx, artifactHash); execErr != nil {
			return execErr
		}
		return artifactoutbox.EnqueueVodTransitionTx(ctx, tx, vodData, &publicv1.UploadAborted{
			Artifact: artifactoutbox.UploadArtifact(artifactHash),
		}, requestedByActor(req.GetActor()))
	}); err != nil {
		s.logger.WithError(err).Error("Failed to finalize aborted artifact")
		return nil, status.Error(codes.Internal, "failed to clean up aborted upload")
	}

	s.logger.WithFields(logging.Fields{
		"artifact_hash": artifactHash,
		"upload_id":     req.UploadId,
		"tenant_id":     req.TenantId,
	}).Info("Aborted VOD multipart upload")

	return &sharedpb.AbortVodUploadResponse{
		Success: true,
		Message: "upload aborted successfully",
	}, nil
}

// DeleteVodAsset deletes a VOD asset
func (s *FoghornGRPCServer) DeleteVodAsset(ctx context.Context, req *sharedpb.DeleteVodAssetRequest) (*sharedpb.DeleteVodAssetResponse, error) {
	// NOTE: tenant_id validation happens at Commodore level (matches clips pattern)
	if req.ArtifactHash == "" {
		return nil, status.Error(codes.InvalidArgument, "artifact_hash is required")
	}

	// Check current status
	// NOTE: tenant_id validation happens at Commodore level (matches clips pattern)
	vodRow, err := foghorndb.New(s.db).GetVodForDeletion(ctx, foghorndb.GetVodForDeletionParams{
		ArtifactHash: req.ArtifactHash, TenantID: req.GetTenantId(),
	})

	if errors.Is(err, sql.ErrNoRows) {
		handled, forwardErr := s.forwardArtifactDeletionToFederation(ctx, "delete_vod", req.ArtifactHash, req.GetTenantId(), deletionRequester(ctx, req.GetRequestedByUserId()))
		if forwardErr != nil {
			return nil, status.Error(codes.Internal, "failed to forward VOD deletion")
		}
		if handled {
			return &sharedpb.DeleteVodAssetResponse{Success: true, Message: "VOD deleted via federation"}, nil
		}
		return nil, status.Error(codes.NotFound, "VOD asset not found")
	} else if err != nil {
		s.logger.WithError(err).Error("Failed to check VOD asset")
		return nil, status.Error(codes.Internal, "failed to check VOD asset")
	}
	currentStatus, s3Key := vodRow.Status.String, vodRow.S3Key

	// A finalized DVR chapter is stored as artifact_type='vod' with origin_type='dvr_chapter',
	// but it is owned by the parent DVR's chapter ledger (foghorn.dvr_chapters). Deleting it
	// through the generic VOD path would erase its bytes while leaving the chapter row pointing
	// at a dead artifact — orphaning the ledger. Chapter deletion must go through the
	// chapter/recording-aware path, so reject it here rather than corrupt the ledger.
	if vodRow.OriginType == "dvr_chapter" {
		return nil, status.Error(codes.FailedPrecondition, "artifact is a DVR chapter; delete via the recording, not as a VOD asset")
	}

	if currentStatus == "deleted" {
		return &sharedpb.DeleteVodAssetResponse{
			Success: false,
			Message: "VOD asset is already deleted",
		}, nil
	}

	// An 'uploading' VOD has no completed object and no node copies — only an in-progress multipart upload. Route it
	// through the DURABLE aborting saga rather than soft-deleting and then best-effort aborting: a best-effort abort can
	// fail after the row is already 'deleted', and no job scans 'deleted' rows for a stranded multipart, so the parts
	// would leak forever. Claiming 'uploading'->'aborting' (guarded, tenant-scoped) records the teardown as a durable
	// obligation the AbortingVodRecoveryJob drains — it aborts the multipart idempotently, then converges to 'deleted'
	// (deleting vod_metadata + emitting DELETED). AbortVodUpload uses the same claim.
	// The claim is the deletion's state change, so artifact_deleted commits with it.
	if currentStatus == "uploading" {
		var n int64
		claimErr := s.withArtifactLifecycleTx(ctx, func(tx *sql.Tx) error {
			var claimTxErr error
			n, claimTxErr = foghorndb.New(tx).ClaimVodAbort(ctx, foghorndb.ClaimVodAbortParams{
				ArtifactHash: req.ArtifactHash, TenantID: req.GetTenantId(),
			})
			if claimTxErr != nil || n == 0 {
				return claimTxErr
			}
			return artifactoutbox.EnqueueArtifactDeletedTx(ctx, tx, req.GetTenantId(), deletionRequester(ctx, req.GetRequestedByUserId()),
				ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD, req.ArtifactHash, "")
		})
		if claimErr != nil {
			s.logger.WithError(claimErr).WithField("artifact_hash", req.ArtifactHash).Error("Failed to claim uploading VOD for abort-on-delete")
			return nil, status.Error(codes.Internal, "failed to delete uploading VOD")
		}
		if n == 0 {
			// A concurrent complete/abort moved the row off 'uploading'; do not claim success against a row we did not
			// transition. The client can retry; the row is converging on its own path.
			return &sharedpb.DeleteVodAssetResponse{Success: false, Message: "VOD upload state changed concurrently; retry delete"}, nil
		}
		return &sharedpb.DeleteVodAssetResponse{Success: true, Message: "VOD upload aborting; deletion will finalize"}, nil
	}

	// DURABLE STATE FIRST: soft-delete the VOD and record the STATUS_DELETED lifecycle event in ONE
	// transaction (durable outbox, tenant-scoped) BEFORE removing any bytes. A byte-first delete
	// could leave a playable catalog row pointing at bytes that are already gone if the DB/outbox
	// tx then fails. The cleanup error is unknown here (cleanup runs after commit). The outbox
	// worker — not decklogClient — owns Decklog delivery.
	vodData := &ipcpb.VodLifecycleData{
		Status:      ipcpb.VodLifecycleData_STATUS_DELETED,
		VodHash:     req.ArtifactHash,
		TenantId:    &req.TenantId,
		CompletedAt: proto.Int64(time.Now().Unix()),
	}
	if vodRow.UserID.Valid && vodRow.UserID.String != "" {
		vodData.UserId = &vodRow.UserID.String
	}
	if vodRow.SizeBytes.Valid && vodRow.SizeBytes.Int64 > 0 {
		sb := uint64(vodRow.SizeBytes.Int64)
		vodData.SizeBytes = &sb
	}
	if vodRow.RetentionUntil.Valid {
		exp := vodRow.RetentionUntil.Time.Unix()
		vodData.ExpiresAt = &exp
	}
	transitioned := false
	if err = s.withArtifactLifecycleTx(ctx, func(tx *sql.Tx) error {
		transitioned = false
		// Retire any outstanding freeze attempt on the terminal transition: a late completion for the
		// abandoned attempt then matches nothing (its request/node is gone). sync_object_key is
		// DELIBERATELY retained so the purge sweep can free an object whose PUT lands after deletion —
		// the delete has authorized-but-not-yet-landed bytes to clean up.
		affected, execErr := foghorndb.New(tx).SoftDeleteVodArtifact(ctx, foghorndb.SoftDeleteVodArtifactParams{
			ArtifactHash: req.ArtifactHash, TenantID: req.TenantId,
		})
		if execErr != nil {
			return execErr
		}
		if affected == 0 {
			// Already deleted (or gone) at UPDATE time — do not enqueue a second DELETED event.
			return nil
		}
		transitioned = true
		if enqErr := artifactoutbox.EnqueueVodLifecycleTx(ctx, tx, vodData); enqErr != nil {
			return enqErr
		}
		return artifactoutbox.EnqueueArtifactDeletedTx(ctx, tx, req.GetTenantId(), deletionRequester(ctx, req.GetRequestedByUserId()),
			ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD, req.ArtifactHash, "")
	}); err != nil {
		s.logger.WithError(err).Error("Failed to delete VOD asset")
		return nil, status.Error(codes.Internal, "failed to delete VOD asset")
	}

	// Lost a concurrent delete race (row already 'deleted' when the guarded UPDATE ran): report
	// already-deleted and do NO physical cleanup — the winning delete owns the bytes. Returning
	// here prevents duplicate DELETED analytics and byte removal for a delete this call did not
	// commit.
	if !transitioned {
		return &sharedpb.DeleteVodAssetResponse{
			Success: false,
			Message: "VOD asset is already deleted",
		}, nil
	}

	// The catalog drops this artifact's playback IDs only when the artifact
	// reconciler projects the deletion; kick it now rather than leave the
	// deleted artifact listed until the next unrelated pass.
	control.NotifyCatalogDirty()
	s.retirePeerArtifactPointers(ctx, req.GetTenantId(), req.ArtifactHash)

	s.logger.WithFields(logging.Fields{
		"artifact_hash": req.ArtifactHash,
		"tenant_id":     req.TenantId,
	}).Info("VOD asset soft-deleted successfully")

	// Physical cleanup runs ONLY after the soft-delete committed. Failures are non-fatal: the
	// catalog is already durably deleted, so any lingering bytes are storage garbage the
	// orphan/purge job reclaims, not a correctness bug. (An 'uploading' VOD never reaches here — it is
	// routed through the durable aborting saga above so its multipart teardown is a tracked obligation.)

	// Send delete request to nodes that have this VOD cached
	nodeIDs, queryErr := foghorndb.New(s.db).ListArtifactNodeIDs(ctx, req.ArtifactHash)
	if queryErr == nil {
		requestID := uuid.NewString()
		for _, nodeID := range nodeIDs {
			deleteReq := &ipcpb.VodDeleteRequest{
				VodHash:   req.ArtifactHash,
				RequestId: requestID,
			}
			if sendErr := control.SendVodDelete(nodeID, deleteReq); sendErr != nil {
				s.logger.WithFields(logging.Fields{
					"artifact_hash": req.ArtifactHash,
					"node_id":       nodeID,
					"error":         sendErr,
				}).Warn("Failed to send VOD delete to storage node, will be cleaned up later")
			} else {
				s.logger.WithFields(logging.Fields{
					"artifact_hash": req.ArtifactHash,
					"node_id":       nodeID,
					"request_id":    requestID,
				}).Debug("Sent VOD delete request to storage node")
			}
		}
	}
	s.sendDeleteToRelayCacheNodes(ctx, req.TenantId, "vod", nodeIDs, req.ArtifactHash)

	// Delete from S3 (cross-cluster aware via the federation delete delegate). The cleaner derives
	// the target from vod_metadata.s3_key, falling back to a.s3_url and finally to the deterministic
	// BuildVodS3Key shape so VODs whose s3_key was never recorded still get cleaned. Skipped for an
	// uploading row whose multipart was just aborted.
	if currentStatus != "uploading" {
		s.deleteArtifactBytesAfterCommit(artifacts.ArtifactRef{
			Hash:                req.ArtifactHash,
			Type:                "vod",
			TenantID:            req.GetTenantId(),
			Format:              vodRow.Format.String,
			VODS3Key:            s3Key,
			S3URL:               vodRow.S3Url.String,
			StorageClusterID:    vodRow.StorageClusterID.String,
			OriginClusterID:     vodRow.OriginClusterID.String,
			ActiveObjectKey:     vodRow.ActiveObjectKey.String,
			ActiveDtshKey:       vodRow.ActiveDtshKey.String,
			OriginalObjectKey:   vodRow.OriginalS3Key.String,
			PendingObjectKey:    vodRow.SyncObjectKey.String,
			DurableBackendLocal: vodRow.DurableBackendLocal,
			BackendID:           vodRow.BackendID.String,
		})
	}

	return &sharedpb.DeleteVodAssetResponse{
		Success: true,
		Message: "VOD asset deleted successfully",
	}, nil
}

// Helper functions for VOD service

func (s *FoghornGRPCServer) getVodAssetInfo(ctx context.Context, artifactHash string) (*sharedpb.VodAssetInfo, error) {
	row, err := foghorndb.New(s.db).GetVodAsset(ctx, artifactHash)
	if err != nil {
		return nil, err
	}
	asset := buildVodAssetInfo(
		row.ID, row.ArtifactHash, row.Status.String, row.StorageLocation, row.Filename, row.Title, row.Description,
		row.SizeBytes, row.DurationMs, row.Resolution, row.VideoCodec, row.AudioCodec, row.BitrateKbps,
		sql.NullString{String: row.S3UploadID, Valid: row.S3UploadID != ""},
		sql.NullString{String: row.S3Key, Valid: row.S3Key != ""}, row.ErrorMessage,
		row.CreatedAt.Time, row.UpdatedAt.Time, row.RetentionUntil,
	)
	if row.OriginalSizeBytes.Valid {
		size := row.OriginalSizeBytes.Int64
		asset.OriginalSizeBytes = &size
	}
	return asset, nil
}

func (s *FoghornGRPCServer) lookupCompletedUploadAsset(artifactHash string, pipelineFailed bool) (*sharedpb.VodAssetInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	asset, err := s.getVodAssetInfo(ctx, artifactHash)
	if err == nil {
		return asset, nil
	}
	if pipelineFailed {
		return &sharedpb.VodAssetInfo{
			ArtifactHash: artifactHash,
			Status:       sharedpb.VodStatus_VOD_STATUS_FAILED,
		}, nil
	}
	return nil, err
}

func (s *FoghornGRPCServer) scanVodAssetRow(row *sql.Row) (*sharedpb.VodAssetInfo, error) {
	var id, artifactHash, statusStr, storageLocation, s3URL, filename, title, description string
	var videoCodec, audioCodec, resolution, s3UploadID, s3Key sql.NullString
	var sizeBytes sql.NullInt64
	var durationMs, bitrateKbps sql.NullInt32
	var errorMessage sql.NullString
	var createdAt, updatedAt time.Time
	var expiresAt sql.NullTime

	err := row.Scan(
		&id, &artifactHash, &statusStr, &sizeBytes,
		&storageLocation, &s3URL, &errorMessage,
		&createdAt, &updatedAt, &expiresAt,
		&filename, &title, &description,
		&durationMs, &resolution, &videoCodec, &audioCodec, &bitrateKbps,
		&s3UploadID, &s3Key,
	)
	if err != nil {
		return nil, err
	}

	return buildVodAssetInfo(
		id, artifactHash, statusStr, storageLocation, filename, title, description,
		sizeBytes, durationMs, resolution, videoCodec, audioCodec, bitrateKbps,
		s3UploadID, s3Key, errorMessage, createdAt, updatedAt, expiresAt,
	), nil
}

func buildVodAssetInfo(
	id, artifactHash, statusStr, storageLocation, filename, title, description string,
	sizeBytes sql.NullInt64, durationMs sql.NullInt32, resolution, videoCodec, audioCodec sql.NullString,
	bitrateKbps sql.NullInt32, s3UploadID, s3Key, errorMessage sql.NullString,
	createdAt, updatedAt time.Time, expiresAt sql.NullTime,
) *sharedpb.VodAssetInfo {
	// Map status string to proto enum
	var protoStatus sharedpb.VodStatus
	switch statusStr {
	case "uploading":
		protoStatus = sharedpb.VodStatus_VOD_STATUS_UPLOADING
	case "processing":
		protoStatus = sharedpb.VodStatus_VOD_STATUS_PROCESSING
	case "completed", "complete", "done", "ready", "synced":
		protoStatus = sharedpb.VodStatus_VOD_STATUS_READY
	case "failed":
		protoStatus = sharedpb.VodStatus_VOD_STATUS_FAILED
	case "deleted":
		protoStatus = sharedpb.VodStatus_VOD_STATUS_DELETED
	default:
		protoStatus = sharedpb.VodStatus_VOD_STATUS_UNSPECIFIED
	}

	asset := &sharedpb.VodAssetInfo{
		Id:              id,
		ArtifactHash:    artifactHash,
		Title:           title,
		Description:     description,
		Filename:        filename,
		Status:          protoStatus,
		StorageLocation: storageLocation,
		CreatedAt:       timestamppb.New(createdAt),
		UpdatedAt:       timestamppb.New(updatedAt),
	}

	if sizeBytes.Valid {
		asset.SizeBytes = &sizeBytes.Int64
	}
	if durationMs.Valid {
		asset.DurationMs = &durationMs.Int32
	}
	if resolution.Valid {
		asset.Resolution = &resolution.String
	}
	if videoCodec.Valid {
		asset.VideoCodec = &videoCodec.String
	}
	if audioCodec.Valid {
		asset.AudioCodec = &audioCodec.String
	}
	if bitrateKbps.Valid {
		asset.BitrateKbps = &bitrateKbps.Int32
	}
	if s3UploadID.Valid {
		asset.S3UploadId = &s3UploadID.String
	}
	if s3Key.Valid {
		asset.S3Key = &s3Key.String
	}
	if errorMessage.Valid {
		asset.ErrorMessage = &errorMessage.String
	}
	if expiresAt.Valid {
		asset.ExpiresAt = timestamppb.New(expiresAt.Time)
	}

	return asset
}

// buildClipDeletedLifecycleData assembles the STAGE_DELETED clip event, enriching tenant/user/
// stream/timing fields from Commodore (a best-effort network lookup) when available. It performs
// no DB writes and is called BEFORE the delete transaction so the enrichment round-trip never
// holds a DB transaction open; the caller enqueues the returned value on its tx.
func (s *FoghornGRPCServer) buildClipDeletedLifecycleData(
	ctx context.Context,
	clipHash string,
	nodeID string,
	sizeBytes sql.NullInt64,
	retentionUntil sql.NullTime,
	internalName sql.NullString,
	denormTenantID sql.NullString,
	denormUserID sql.NullString,
	cleanupError string,
) *ipcpb.ClipLifecycleData {
	var (
		tenantIDStr     string
		userIDStr       string
		internalNameStr string
		streamID        string
		clipMode        *string
		startUnix       *int64
		stopUnix        *int64
		startMs         *int64
		stopMs          *int64
		durationSec     *int64
	)

	if denormTenantID.Valid {
		tenantIDStr = denormTenantID.String
	}
	if denormUserID.Valid {
		userIDStr = denormUserID.String
	}
	if internalName.Valid {
		internalNameStr = internalName.String
	}

	if control.CommodoreClient != nil {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if resp, err := control.CommodoreClient.ResolveClipHash(cctx, clipHash); err == nil && resp.Found {
			if resp.TenantId != "" {
				tenantIDStr = resp.TenantId
			}
			if resp.UserId != "" {
				userIDStr = resp.UserId
			}
			if resp.StreamInternalName != "" {
				internalNameStr = resp.StreamInternalName
			}
			if resp.StreamId != "" {
				streamID = resp.StreamId
			}
			if resp.ClipMode != "" {
				m := resp.ClipMode
				clipMode = &m
			}
			if resp.StartTime > 0 && resp.Duration > 0 {
				sMs := resp.StartTime
				eMs := resp.StartTime + resp.Duration
				sU := sMs / 1000
				eU := eMs / 1000
				dS := resp.Duration / 1000
				startMs, stopMs = &sMs, &eMs
				startUnix, stopUnix = &sU, &eU
				durationSec = &dS
			}
		}
	}

	clipData := &ipcpb.ClipLifecycleData{
		Stage:    ipcpb.ClipLifecycleData_STAGE_DELETED,
		ClipHash: clipHash,
	}
	if cleanupError != "" {
		clipData.Error = &cleanupError
	}
	if nodeID != "" {
		clipData.NodeId = &nodeID
	}
	if tenantIDStr != "" {
		clipData.TenantId = &tenantIDStr
	}
	if internalNameStr != "" {
		clipData.StreamInternalName = &internalNameStr
	}
	if streamID != "" {
		clipData.StreamId = &streamID
	}
	if userIDStr != "" {
		clipData.UserId = &userIDStr
	}
	if sizeBytes.Valid && sizeBytes.Int64 > 0 {
		sb := uint64(sizeBytes.Int64)
		clipData.SizeBytes = &sb
	}
	if retentionUntil.Valid {
		exp := retentionUntil.Time.Unix()
		clipData.ExpiresAt = &exp
	}
	clipData.ClipMode = clipMode
	clipData.StartUnix = startUnix
	clipData.StopUnix = stopUnix
	clipData.StartMs = startMs
	clipData.StopMs = stopMs
	clipData.DurationSec = durationSec

	return clipData
}

// TerminateTenantStreams stops active sessions for every stream in the tenant.
func (s *FoghornGRPCServer) TerminateTenantStreams(ctx context.Context, req *foghorncontrolpb.TerminateTenantStreamsRequest) (*foghorncontrolpb.TerminateTenantStreamsResponse, error) {
	if req.GetTenantId() == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}
	return s.terminateStreamSessions(ctx, req.GetTenantId(), req.GetReason(), nil)
}

// TerminateStreamSessions refuses an empty scope rather than escalating it to the tenant.
func (s *FoghornGRPCServer) TerminateStreamSessions(ctx context.Context, req *foghorncontrolpb.TerminateStreamSessionsRequest) (*foghorncontrolpb.TerminateTenantStreamsResponse, error) {
	if req.GetTenantId() == "" || len(req.GetStreamNames()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and non-empty stream_names are required")
	}
	for _, name := range req.GetStreamNames() {
		if strings.TrimSpace(name) == "" {
			return nil, status.Error(codes.InvalidArgument, "stream_names must not contain empty names")
		}
	}
	return s.terminateStreamSessions(ctx, req.GetTenantId(), req.GetReason(), req.GetStreamNames())
}

func (s *FoghornGRPCServer) terminateStreamSessions(ctx context.Context, tenantID, reason string, names []string) (*foghorncontrolpb.TerminateTenantStreamsResponse, error) {
	s.logger.WithFields(logging.Fields{
		"tenant_id": tenantID,
		"reason":    reason,
	}).Info("Terminating tenant streams")

	// A publisher whose session has ended is not in the stream state, so it is stopped from the
	// session records. A failed read leaves the whole stop pending.
	endedFailed := false
	if s.db != nil {
		if err := control.StopEndedPublishers(ctx, s.db, tenantID, names, reason, control.SendDrainStream, s.logger); err != nil {
			s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Failed to stop publishers of ended sessions")
			endedFailed = true
		}
	}

	// Get all active streams for this tenant from the stream state manager
	streams := s.lb.GetStreamsByTenant(tenantID)
	if len(streams) == 0 && !endedFailed {
		s.logger.WithField("tenant_id", tenantID).Debug("No active streams to terminate")
		return &foghorncontrolpb.TerminateTenantStreamsResponse{
			StreamsTerminated:  0,
			SessionsTerminated: 0,
			StreamNames:        []string{},
		}, nil
	}

	// Group streams by node for efficient batch stop_sessions calls
	streamsByNode := make(map[string][]string)
	acknowledged := make(map[string]bool)
	scope := make(map[string]bool, len(names))
	for _, name := range names {
		scope[name] = true
	}
	for _, stream := range streams {
		if len(scope) != 0 && !scope[stream.InternalName] {
			continue
		}
		// Get the node from stream instances
		instances := s.lb.GetStreamInstances(stream.InternalName)
		for nodeID := range instances {
			streamsByNode[nodeID] = append(streamsByNode[nodeID], stream.InternalName)
		}
	}

	// Send stop_sessions to each node
	sessionsTerminated := int32(0)
	failed := endedFailed
	var resultMu sync.Mutex
	var stops sync.WaitGroup
	type stopTarget struct {
		nodeID string
		names  []string
	}
	targets := make(chan stopTarget)
	for range min(len(streamsByNode), 8) {
		stops.Go(func() {
			for target := range targets {
				callCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
				err := control.SendStopSessionsContext(callCtx, target.nodeID, &ipcpb.StopSessionsRequest{StreamNames: target.names, TenantId: tenantID, Reason: reason})
				cancel()
				if err != nil {
					s.logger.WithFields(logging.Fields{"node_id": target.nodeID, "tenant_id": tenantID, "error": err}).Warn("Failed to confirm stop_sessions on node")
				}
				resultMu.Lock()
				if err != nil {
					failed = true
				} else {
					sessionsTerminated += int32(len(target.names))
					for _, name := range target.names {
						acknowledged[name] = true
					}
				}
				resultMu.Unlock()
			}
		})
	}
dispatch:
	for nodeID, names := range streamsByNode {
		select {
		case targets <- stopTarget{nodeID: nodeID, names: names}:
		case <-ctx.Done():
			resultMu.Lock()
			failed = true
			resultMu.Unlock()
			break dispatch
		}
	}
	close(targets)
	stops.Wait()

	allStreamNames := make([]string, 0, len(acknowledged))
	for name := range acknowledged {
		allStreamNames = append(allStreamNames, name)
	}
	sort.Strings(allStreamNames)
	s.logger.WithFields(logging.Fields{
		"tenant_id":           tenantID,
		"streams_terminated":  len(allStreamNames),
		"sessions_terminated": sessionsTerminated,
		"stream_names":        allStreamNames,
	}).Info("Tenant stream termination completed")
	if failed {
		return nil, grpcutil.PendingStreamStop(&foghorncontrolpb.TerminateTenantStreamsResponse{StreamsTerminated: int32(len(allStreamNames)), SessionsTerminated: sessionsTerminated, StreamNames: allStreamNames})
	}

	return &foghorncontrolpb.TerminateTenantStreamsResponse{
		StreamsTerminated:  int32(len(allStreamNames)),
		SessionsTerminated: sessionsTerminated,
		StreamNames:        allStreamNames,
	}, nil
}

// InvalidatePlaybackAuth sends invalidate_sessions to Helmsman nodes holding
// the listed live streams or artifacts. Called by Commodore after a playback
// policy or signing-key mutation. The re-fired USER_NEW reads the fresh policy
// and decides allow/deny per session. Empty internal_names fans out across the
// tenant's known live streams and artifact sessions.
func (s *FoghornGRPCServer) InvalidatePlaybackAuth(ctx context.Context, req *foghornpb.InvalidatePlaybackAuthRequest) (*foghornpb.InvalidatePlaybackAuthResponse, error) {
	if req.GetTenantId() == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}
	if strings.EqualFold(strings.TrimSpace(req.GetReason()), "bundle_revoke") {
		s.logger.WithFields(logging.Fields{
			"tenant_id": req.GetTenantId(), "stream_id": req.GetStreamId(), "bundle_min_version": req.GetBundleMinVersion(),
		}).Info("Ignoring retired policy-bundle invalidation; media-authority replacement owns convergence")
		return &foghornpb.InvalidatePlaybackAuthResponse{}, nil
	}

	names := s.resolvePlaybackAuthInvalidationNames(ctx, req.GetTenantId(), req.GetInternalNames())
	if len(names) == 0 {
		return &foghornpb.InvalidatePlaybackAuthResponse{}, nil
	}

	if s.cacheInvalidator != nil {
		s.cacheInvalidator.InvalidatePlaybackAuthCache(req.GetTenantId(), names)
	}

	// Group by node so each Helmsman gets a single batched call.
	streamsByNode := make(map[string][]string)
	for _, name := range names {
		instances := s.lb.GetStreamInstances(name)
		for nodeID := range instances {
			streamsByNode[nodeID] = append(streamsByNode[nodeID], name)
		}
		for nodeID := range s.artifactSessionNodes(ctx, req.GetTenantId(), name) {
			streamsByNode[nodeID] = append(streamsByNode[nodeID], name)
		}
	}

	dispatched := int32(0)
	attempted := int32(len(streamsByNode))
	failedNodeIDs := make([]string, 0)
	for nodeID, nodeStreams := range streamsByNode {
		invReq := &ipcpb.InvalidateSessionsRequest{
			StreamNames: nodeStreams,
			TenantId:    req.GetTenantId(),
			Reason:      req.GetReason(),
		}
		if err := control.SendInvalidateSessions(nodeID, invReq); err != nil {
			s.logger.WithFields(logging.Fields{
				"node_id":   nodeID,
				"tenant_id": req.GetTenantId(),
				"reason":    req.GetReason(),
				"error":     err,
			}).Warn("Failed to dispatch invalidate_sessions to node")
			failedNodeIDs = append(failedNodeIDs, nodeID)
			continue
		}
		dispatched++
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":           req.GetTenantId(),
		"reason":              req.GetReason(),
		"streams_invalidated": len(names),
		"nodes_attempted":     attempted,
		"nodes_dispatched":    dispatched,
		"nodes_failed":        len(failedNodeIDs),
	}).Info("Dispatched invalidate_sessions for playback-policy change")

	return &foghornpb.InvalidatePlaybackAuthResponse{
		StreamsInvalidated: int32(len(names)),
		NodesDispatched:    dispatched,
		NodesAttempted:     attempted,
		NodesFailed:        int32(len(failedNodeIDs)),
		FailedNodeIds:      failedNodeIDs,
	}, nil
}

func (s *FoghornGRPCServer) resolvePlaybackAuthInvalidationNames(ctx context.Context, tenantID string, requested []string) []string {
	seen := map[string]struct{}{}
	add := func(name string, out *[]string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		*out = append(*out, name)
	}

	var names []string
	if len(requested) > 0 {
		for _, name := range requested {
			add(name, &names)
		}
		return names
	}

	for _, st := range s.lb.GetStreamsByTenant(tenantID) {
		add(st.InternalName, &names)
	}
	for _, name := range s.tenantArtifactSessionNames(ctx, tenantID) {
		add(name, &names)
	}
	return names
}

func (s *FoghornGRPCServer) tenantArtifactSessionNames(ctx context.Context, tenantID string) []string {
	if s.db == nil || tenantID == "" {
		return nil
	}
	names, err := foghorndb.New(s.db).ListTenantArtifactSessionNames(ctx, tenantID)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("playback-auth invalidation: artifact lookup failed")
		return nil
	}
	result := make([]string, 0, len(names))
	for _, name := range names {
		result = append(result, artifactSessionName(name.String))
	}
	return result
}

func (s *FoghornGRPCServer) artifactSessionNodes(ctx context.Context, tenantID, internalName string) map[string]struct{} {
	nodes := map[string]struct{}{}
	hash := s.artifactHashForSessionName(ctx, tenantID, internalName)
	if hash == "" {
		return nodes
	}
	for _, node := range state.DefaultManager().FindNodesByArtifactHash(hash) {
		if node.NodeID != "" {
			nodes[node.NodeID] = struct{}{}
		}
	}
	if len(nodes) > 0 || s.db == nil {
		return nodes
	}
	nodeIDs, err := foghorndb.New(s.db).ListTenantArtifactNodes(ctx, foghorndb.ListTenantArtifactNodesParams{
		ArtifactHash: hash, TenantID: tenantID,
	})
	if err != nil {
		s.logger.WithError(err).WithField("artifact_hash", hash).Warn("playback-auth invalidation: artifact node lookup failed")
		return nodes
	}
	for _, nodeID := range nodeIDs {
		if nodeID != "" {
			nodes[nodeID] = struct{}{}
		}
	}
	return nodes
}

func (s *FoghornGRPCServer) artifactHashForSessionName(ctx context.Context, tenantID, internalName string) string {
	if s.db == nil || tenantID == "" || internalName == "" {
		return ""
	}
	bare := mist.ExtractInternalName(internalName)
	hash, err := foghorndb.New(s.db).FindArtifactHashForSession(ctx, foghorndb.FindArtifactHashForSessionParams{
		InternalName: sql.NullString{String: bare, Valid: true}, TenantID: tenantID,
	})
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.logger.WithError(err).WithField("internal_name", bare).Warn("playback-auth invalidation: artifact hash lookup failed")
		}
		return ""
	}
	return hash
}

func artifactSessionName(internalName string) string {
	internalName = strings.TrimSpace(internalName)
	if internalName == "" || strings.Contains(internalName, "+") {
		return internalName
	}
	return "vod+" + internalName
}

// InvalidateTenantCache clears cached suspension status for a tenant (called on reactivation)
func (s *FoghornGRPCServer) InvalidateTenantCache(ctx context.Context, req *foghorncontrolpb.InvalidateTenantCacheRequest) (*foghorncontrolpb.InvalidateTenantCacheResponse, error) {
	if req.TenantId == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	if s.cacheInvalidator == nil {
		s.logger.WithField("tenant_id", req.TenantId).Warn("Cache invalidator not configured, skipping cache invalidation")
		return &foghorncontrolpb.InvalidateTenantCacheResponse{
			EntriesInvalidated: 0,
		}, nil
	}

	entriesInvalidated := s.cacheInvalidator.InvalidateTenantCache(req.TenantId)

	s.logger.WithFields(logging.Fields{
		"tenant_id":           req.TenantId,
		"reason":              req.Reason,
		"entries_invalidated": entriesInvalidated,
	}).Info("Invalidated tenant cache entries")

	return &foghorncontrolpb.InvalidateTenantCacheResponse{
		EntriesInvalidated: int32(entriesInvalidated),
	}, nil
}

func (s *FoghornGRPCServer) PushNodeCapacity(ctx context.Context, req *foghornpb.PushNodeCapacityRequest) (*foghornpb.PushNodeCapacityResponse, error) {
	nodeID := strings.TrimSpace(req.GetNodeId())
	if nodeID == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id is required")
	}
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "capacity delivery requires service authentication")
	}
	revision, delivered, err := control.PushNodeCapacity(nodeID)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "push node capacity: %v", err)
	}
	return &foghornpb.PushNodeCapacityResponse{ComposedRevision: revision, Delivered: delivered}, nil
}

// SetNodeOperationalMode changes a node's operational mode with tenant ownership validation.
func (s *FoghornGRPCServer) SetNodeOperationalMode(ctx context.Context, req *foghorncontrolpb.SetNodeModeRequest) (*foghorncontrolpb.SetNodeModeResponse, error) {
	nodeID := strings.TrimSpace(req.GetNodeId())
	if nodeID == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id is required")
	}

	ns := state.DefaultManager().GetNodeState(nodeID)
	if ns == nil {
		return nil, status.Error(codes.NotFound, "node not found")
	}
	if err := authorizeNodeLifecycle(ctx, ns); err != nil {
		return nil, err
	}

	mode := state.NodeOperationalMode(strings.ToLower(strings.TrimSpace(req.GetMode())))
	if err := state.DefaultManager().SetNodeOperationalMode(ctx, nodeID, mode, strings.TrimSpace(req.GetSetBy())); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid mode: %v", err)
	}

	protoMode := handlers.StateToProtoMode(mode)
	if err := control.PushOperationalMode(nodeID, protoMode); err != nil {
		s.logger.WithFields(logging.Fields{
			"node_id": nodeID,
			"mode":    mode,
			"error":   err,
		}).Warn("Failed to push operational mode to node (may not be connected)")
	}

	return &foghorncontrolpb.SetNodeModeResponse{
		NodeId:  nodeID,
		Mode:    string(state.DefaultManager().GetNodeOperationalMode(nodeID)),
		Message: fmt.Sprintf("Node %s set to %s", nodeID, mode),
		Status:  foghorncontrolpb.SetNodeModeStatus_SET_NODE_MODE_STATUS_SUCCESS,
	}, nil
}

// GetNodeHealth returns real-time health and routing state for a node.
func (s *FoghornGRPCServer) GetNodeHealth(ctx context.Context, req *foghorncontrolpb.GetNodeHealthRequest) (*foghorncontrolpb.GetNodeHealthResponse, error) {
	nodeID := strings.TrimSpace(req.GetNodeId())
	if nodeID == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id is required")
	}

	ns := state.DefaultManager().GetNodeState(nodeID)
	if ns == nil {
		return nil, status.Error(codes.NotFound, "node not found")
	}
	if operatorErr := middleware.RequirePlatformOperatorJWT(ctx); operatorErr != nil {
		if err := authorizeNodeLifecycle(ctx, ns); err != nil {
			return nil, err
		}
	}

	lastHB := ""
	if !ns.LastHeartbeat.IsZero() {
		lastHB = ns.LastHeartbeat.UTC().Format(time.RFC3339)
	}

	resp := &foghorncontrolpb.GetNodeHealthResponse{
		NodeId:            nodeID,
		OperationalMode:   string(state.DefaultManager().GetNodeOperationalMode(nodeID)),
		IsHealthy:         ns.IsHealthy && !ns.IsStale,
		ActiveViewers:     int32(state.DefaultManager().GetNodeActiveViewers(nodeID)),
		ActiveStreams:     int32(state.DefaultManager().GetNodeActiveStreams(nodeID)),
		LastHeartbeat:     lastHB,
		ClusterId:         ns.ClusterID,
		TenantId:          ns.TenantID,
		CpuPercent:        ns.CPU,
		RamUsedMb:         ns.RAMCurrent / (1024 * 1024),
		RamMaxMb:          ns.RAMMax / (1024 * 1024),
		BandwidthUpMbps:   ns.UpSpeed * 8 / 1_000_000,
		BandwidthDownMbps: ns.DownSpeed * 8 / 1_000_000,
		BwLimitMbps:       ns.BWLimit * 8 / 1_000_000,
		DiskTotalBytes:    ns.DiskTotalBytes,
		DiskUsedBytes:     ns.DiskUsedBytes,
		Location:          ns.Location,

		ProvisionedConfigCliVersion:   ns.ProvisionedConfigCLIVersion,
		ProvisionedConfigDigest:       ns.ProvisionedConfigDigest,
		ProvisionedConfigRenderDigest: ns.ProvisionedConfigRenderDigest,
		HostFacts:                     nodeHostFactsResponse(ns.HostFacts),
		CapacityRevisionApplied:       ns.CapacityRevisionApplied,
		EgressUsableMbps:              float64((capacity.Link{Budget: uint64(ns.BWLimit)}).Usable()) * 8 / 1_000_000,
		EgressReservedMbps:            float64(ns.AddBandwidth) * 8 / 1_000_000,
		ObservedSource:                ns.ObservedSource,
	}
	budget := ns.Capacity
	if budget == nil {
		budget = state.DefaultNodeCapacity()
	}
	resp.BudgetSource = budget.GetEgressSource()
	resp.CapacityRevisionComposed = budget.GetRevision()
	for _, capability := range []struct {
		name    string
		enabled bool
	}{{"ingest", ns.CapIngest}, {"edge", ns.CapEdge}, {"storage", ns.CapStorage}, {"processing", ns.CapProcessing}} {
		if capability.enabled {
			resp.Capabilities = append(resp.Capabilities, capability.name)
		}
	}
	if ns.Latitude != nil {
		resp.Latitude = ns.Latitude
	}
	if ns.Longitude != nil {
		resp.Longitude = ns.Longitude
	}
	resp.ComponentVersions = s.loadNodeComponentVersions(ctx, nodeID)
	return resp, nil
}

func (s *FoghornGRPCServer) loadNodeComponentVersions(ctx context.Context, nodeID string) []*foghorncontrolpb.NodeComponentVersion {
	if s == nil || s.db == nil {
		return nil
	}
	rows, err := foghorndb.New(s.db).ListNodeComponentVersions(ctx, nodeID)
	if err != nil {
		return nil
	}
	out := make([]*foghorncontrolpb.NodeComponentVersion, 0, len(rows))
	for _, row := range rows {
		out = append(out, &foghorncontrolpb.NodeComponentVersion{Component: row.Component, Version: row.CurrentVersion})
	}
	return out
}

func authorizeNodeLifecycle(ctx context.Context, ns *state.NodeState) error {
	if ctxkeys.GetAuthType(ctx) == "service" {
		return nil
	}
	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return status.Error(codes.Unauthenticated, "node lifecycle authentication required")
	}
	if ns.TenantID == "" || ns.TenantID != tenantID {
		return status.Error(codes.PermissionDenied, "node is not owned by this tenant")
	}
	return nil
}

// checkStorageEntitlement rejects new durable artifact writes when the
// tenant's current artifact bytes (plus any known additionalBytes) would
// meet or exceed their storage_limit_bytes entitlement. Returns a gRPC
// ResourceExhausted error on cap breach; nil otherwise.
//
// Fails open on Purser/DB errors — admission should not break on infra
// blips. The cap is per-tenant, point-in-time, and orthogonal to the
// storage_gb_seconds_cold billing meter (which is time-weighted and drives
// invoice lines, not admission).
func (s *FoghornGRPCServer) checkStorageEntitlement(ctx context.Context, tenantID string, additionalBytes int64) error {
	if s.purserClient == nil || tenantID == "" {
		return nil
	}
	billingStatus, err := s.purserClient.GetTenantBillingStatus(ctx, tenantID)
	if err != nil || billingStatus == nil {
		// Fail-open: log and admit. Misbehaving Purser must not block writes.
		if err != nil {
			s.logger.WithFields(logging.Fields{
				"tenant_id": tenantID,
				"error":     err,
			}).Warn("Storage entitlement check skipped: failed to resolve billing status")
		}
		return nil
	}
	limit := billingStatus.GetStorageLimitBytes()
	if limit <= 0 {
		return nil
	}

	current, err := foghorndb.New(s.db).SumTenantActiveArtifactBytes(ctx, tenantID)
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"error":     err,
		}).Warn("Storage entitlement check skipped: failed to sum tenant artifact bytes")
		return nil //nolint:nilerr // fail-open: DB outage must not block durable writes
	}

	return storageCapDecision(current, additionalBytes, limit)
}

// storageCapDecision returns ResourceExhausted when (current + additional)
// would breach the cap, or when current already meets it. additionalBytes=0
// means the caller cannot pre-declare a size (DVR start, clip export) — in
// that case only the at-or-over-cap rule applies, allowing best-effort writes
// while the tenant still has headroom. Extracted from checkStorageEntitlement
// so the policy is unit-testable without Purser/DB mocks.
func storageCapDecision(currentBytes, additionalBytes, limitBytes int64) error {
	if limitBytes <= 0 {
		return nil
	}
	overCap := currentBytes >= limitBytes
	wouldOverCap := additionalBytes > 0 && additionalBytes > limitBytes-currentBytes
	if !overCap && !wouldOverCap {
		return nil
	}
	return grpcutil.StorageLimitError(currentBytes, max(additionalBytes, 0), limitBytes)
}

// dvrStorageCandidates is how many of the best-scored storage nodes a recording
// start considers before it falls back to the best one.
const dvrStorageCandidates = 8

// selectDVRStorageNode returns the best-scored storage node that may read the
// recording's source, taking the nodes of requestedCluster before those of
// other clusters: the recording's origin is its storage node's cluster, and
// the request or the stream names the cluster it belongs to. The source
// address rules allow a private address only between nodes of one owner, so a
// node of another owner with a better score can be unable to read a source
// that the source's own storage can. Only a refusal skips a candidate; a
// decision that cannot be read leaves it to the source address check of the
// start. When no candidate may read the source, the first one is returned and
// that check refuses the start.
func (s *FoghornGRPCServer) selectDVRStorageNode(ctx context.Context, req *sharedpb.StartDVRRequest, sourceNodeID, requestedCluster string) (string, string, error) {
	scored, err := s.lb.GetTopNodesWithScores(ctx, "", 0, 0, map[string]int{}, "", 0, false)
	if err != nil {
		return "", "", err
	}
	nodes := dvrStorageCandidateOrder(scored, requestedCluster)
	if len(nodes) == 0 {
		return "", "", fmt.Errorf("no suitable nodes found")
	}
	if len(nodes) == 1 {
		return nodes[0].Host, s.lb.GetNodeIDByHost(nodes[0].Host), nil
	}
	var sourceURL string
	if name, nameErr := dvrBoundSourceStreamName(ctx, req, sourceNodeID); nameErr == nil {
		sourceURL = control.BuildDTSCURI(sourceNodeID, name, s.logger)
	}
	for _, node := range nodes {
		nodeID := node.NodeID
		if nodeID == "" {
			nodeID = s.lb.GetNodeIDByHost(node.Host)
		}
		if nodeID == "" {
			continue
		}
		if nodeID == sourceNodeID || sourceURL == "" {
			return node.Host, nodeID, nil
		}
		if _, addressErr := control.DVRSourceURL(ctx, req.GetTenantId(), sourceNodeID, nodeID, sourceURL); !errors.Is(addressErr, noderelay.ErrRefused) {
			return node.Host, nodeID, nil
		}
	}
	return nodes[0].Host, s.lb.GetNodeIDByHost(nodes[0].Host), nil
}

// dvrStorageCandidateOrder returns the dvrStorageCandidates best-scored nodes,
// those of requestedCluster first, each group in score order.
func dvrStorageCandidateOrder(scored []balancer.NodeWithScore, requestedCluster string) []balancer.NodeWithScore {
	requestedCluster = strings.TrimSpace(requestedCluster)
	ordered := make([]balancer.NodeWithScore, 0, len(scored))
	if requestedCluster != "" {
		for _, node := range scored {
			if node.ClusterID == requestedCluster {
				ordered = append(ordered, node)
			}
		}
	}
	for _, node := range scored {
		if requestedCluster == "" || node.ClusterID != requestedCluster {
			ordered = append(ordered, node)
		}
	}
	if len(ordered) > dvrStorageCandidates {
		ordered = ordered[:dvrStorageCandidates]
	}
	return ordered
}
