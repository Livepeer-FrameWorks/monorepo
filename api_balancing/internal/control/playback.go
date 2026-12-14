package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"sort"
	"strings"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/geo"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pullsource"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ErrOriginClusterUnreachable marks a cross-cell artifact whose origin the
// tenant is entitled to, but which this cell cannot currently reach.
var ErrOriginClusterUnreachable = errors.New("origin cluster unreachable")

func peerClusterIDs(peers []*clusterpeerpb.TenantClusterPeer) []string {
	ids := make([]string, 0, len(peers))
	for _, peer := range peers {
		if id := peer.GetClusterId(); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// ContentResolution contains the result of resolving a playback request input
type ContentResolution struct {
	ContentType                 string // "live", "clip", "dvr", "vod", or "chapter"
	ContentId                   string // Public view key (playback_id) for live/clip/dvr/vod
	FixedNode                   string // Storage node URL for VOD content, empty for live
	FixedNodeID                 string // Storage node ID for VOD content
	TenantId                    string
	UserId                      string
	StreamId                    string
	InternalName                string                             // Original stream internal name (for clips/DVR: the source stream)
	ArtifactHash                string                             // Stable artifact identity for clip/DVR/VOD
	ArtifactID                  string                             // Signed artifact authority identifier (catalog row ID)
	OriginClusterID             string                             // Cluster that created the object
	IngestMode                  string                             // "push" or "pull" for live streams
	ClusterPeers                []*clusterpeerpb.TenantClusterPeer // Tenant's cluster context from Commodore (free with every resolve)
	AuthorityClusterPeers       []*clusterpeerpb.TenantClusterPeer // Stable grants for source access and local-authority comparison
	ParentStreamInternalName    string                             // Parent live-stream routing identity for stream-derived artifacts
	OfficialClusterID           string
	AllowPlatformSharedPlayback bool
	RequiresAuth                bool
	// LocalAuthority is true only when identity and policy came from a
	// verified, ready Foghorn media-authority projection. Downstream routing
	// uses it to avoid re-resolving the same object through Commodore.
	LocalAuthority bool
	// ActiveIngestClusterID is the cluster where a live stream currently ingests,
	// authoritative as of this resolve. Thumbnail URL construction reuses it to pick
	// the ingest cell's Chandler instead of issuing a second per-viewer Commodore RPC.
	ActiveIngestClusterID string
}

// DVRChapterPolicyPlaybackID resolves a chapter playback ID to its
// parent DVR's playback ID so policy enforcement evaluates the
// parent's protected-playback object. Non-chapter inputs pass
// through unchanged.
//
// commodore.dvr_chapter_playback is the single authority for chapter
// playback IDs (see docs/standards/dvr-chapters.md). Anything not in
// that table is not a chapter playback ID and needs no walk.
func DVRChapterPolicyPlaybackID(ctx context.Context, contentID string) string {
	if contentID == "" || CommodoreClient == nil {
		return contentID
	}
	chapterPB, err := CommodoreClient.ResolveChapterPlaybackID(ctx, contentID)
	if err != nil || chapterPB == nil || !chapterPB.GetFound() {
		return contentID
	}
	return chapterParentPlaybackID(ctx, chapterPB.GetChapterId(), contentID)
}

// chapterParentPlaybackID walks chapter row → parent DVR → Commodore
// playback ID. Returns fallback when any hop fails so policy
// enforcement defaults to the original input (treated as protected per
// the existing fail-closed contract).
func chapterParentPlaybackID(ctx context.Context, chapterID, fallback string) string {
	chapter, err := GetChapter(ctx, chapterID)
	if err != nil {
		return fallback
	}
	dvr, err := CommodoreClient.ResolveDVRHash(ctx, chapter.ArtifactHash)
	if err != nil || !dvr.GetFound() || dvr.GetPlaybackId() == "" {
		return fallback
	}
	return dvr.GetPlaybackId()
}

// DVRChapterPolicyInternalName mirrors DVRChapterPolicyPlaybackID for
// the Mist internal_name surface (USER_NEW). Chapter artifacts are
// stored in foghorn.artifacts with internal_name == artifact_hash and
// origin_type='dvr_chapter'; that row is the single authority for
// "this internal_name is a chapter". Non-chapter inputs pass through
// unchanged.
func DVRChapterPolicyInternalName(ctx context.Context, internalName string) string {
	if internalName == "" || CommodoreClient == nil {
		return internalName
	}
	bare := strings.TrimPrefix(internalName, "vod+")
	chapterID := chapterOriginIDForArtifact(ctx, bare)
	if chapterID == "" {
		return internalName
	}
	return chapterParentInternalName(ctx, chapterID, internalName)
}

func chapterParentInternalName(ctx context.Context, chapterID, fallback string) string {
	chapter, err := GetChapter(ctx, chapterID)
	if err != nil {
		return fallback
	}
	dvr, err := CommodoreClient.ResolveDVRHash(ctx, chapter.ArtifactHash)
	if err != nil || !dvr.GetFound() || dvr.GetInternalName() == "" {
		return fallback
	}
	return dvr.GetInternalName()
}

// chapterOriginIDForArtifact returns origin_id when the artifact is a
// chapter-origin VOD (origin_type='dvr_chapter'), else empty string.
func chapterOriginIDForArtifact(ctx context.Context, artifactHash string) string {
	if db == nil || artifactHash == "" {
		return ""
	}
	row, err := foghorndb.New(db).GetArtifactOrigin(ctx, artifactHash)
	if err != nil {
		return ""
	}
	originType, originID := row.OriginType, row.OriginID
	if originType.Valid && originType.String == "dvr_chapter" && originID.Valid {
		return originID.String
	}
	return ""
}

type PlaybackPolicyTarget struct {
	ContentID    string
	InternalName string
}

func ResolvePlaybackPolicyTarget(ctx context.Context, contentID, internalName string) PlaybackPolicyTarget {
	target := PlaybackPolicyTarget{
		ContentID:    strings.TrimSpace(contentID),
		InternalName: strings.TrimSpace(internalName),
	}
	if policyContentID := DVRChapterPolicyPlaybackID(ctx, target.ContentID); policyContentID != "" {
		target.ContentID = policyContentID
	}
	if policyInternalName := DVRChapterPolicyInternalName(ctx, target.InternalName); policyInternalName != "" {
		target.InternalName = policyInternalName
	}
	return target
}

func (r *ContentResolution) RoutingInternalName() string {
	if r == nil {
		return ""
	}
	internalName := strings.TrimSpace(r.InternalName)
	if strings.EqualFold(r.IngestMode, "pull") && internalName != "" &&
		!strings.HasPrefix(internalName, "pull+") && !strings.HasPrefix(internalName, "live+") {
		return "pull+" + internalName
	}
	return internalName
}

// ArtifactPlaybackIdentity projects an already-resolved artifact into the
// legacy resolver contract used by the placement engine. It contains routing
// authority only; descriptive catalog metadata remains optional.
func (r *ContentResolution) ArtifactPlaybackIdentity() *commodorepb.ResolveArtifactPlaybackIDResponse {
	if r == nil || r.ArtifactHash == "" || r.ContentType == "live" {
		return nil
	}
	return &commodorepb.ResolveArtifactPlaybackIDResponse{
		Found: true, ArtifactHash: r.ArtifactHash, InternalName: strings.TrimPrefix(strings.TrimPrefix(r.InternalName, "vod+"), "dvr+"),
		TenantId: r.TenantId, UserId: r.UserId, StreamId: r.StreamId, ContentType: r.ContentType,
		OriginClusterId: r.OriginClusterID, ClusterPeers: r.ClusterPeers, AuthorityClusterPeers: r.AuthorityClusterPeers,
		RequiresAuth: r.RequiresAuth, ParentStreamInternalName: r.ParentStreamInternalName,
	}
}

// ArtifactInternalNameIdentity is the corresponding STREAM_SOURCE/DVR
// dispatch identity. Keeping this conversion beside ContentResolution avoids
// separate HTTP and gRPC interpretations of signed authority.
func (r *ContentResolution) ArtifactInternalNameIdentity() *commodorepb.ResolveArtifactInternalNameResponse {
	identity := r.ArtifactPlaybackIdentity()
	if identity == nil {
		return nil
	}
	return &commodorepb.ResolveArtifactInternalNameResponse{
		Found: identity.GetFound(), ArtifactHash: identity.GetArtifactHash(), InternalName: identity.GetInternalName(),
		TenantId: identity.GetTenantId(), UserId: identity.GetUserId(), StreamId: identity.GetStreamId(),
		ContentType: identity.GetContentType(), OriginClusterId: identity.GetOriginClusterId(),
		ClusterPeers: identity.GetClusterPeers(), AuthorityClusterPeers: identity.GetAuthorityClusterPeers(),
		RequiresAuth: identity.GetRequiresAuth(), ParentStreamInternalName: identity.GetParentStreamInternalName(),
	}
}

// ErrPlaybackContentNotFound reports that the requested content has no live
// artifact in this cell: it was never here or it has been deleted. The catalog
// projection of a deletion runs after the delete commits, so a viewer can still
// resolve a deleted artifact's playback ID for a moment; the front doors answer
// this error as not-found, never as a resolution failure.
var ErrPlaybackContentNotFound = errors.New("content not found")

// PrepareArtifactNotFoundRefusal is the PrepareArtifact refusal an origin cell
// answers when it holds no live artifact for the hash and tenant, including
// one it has deleted. The asking cell maps it to ErrPlaybackContentNotFound.
const PrepareArtifactNotFoundRefusal = "artifact not found"

// ErrPlaybackContentFailed reports that the requested artifact's upload or
// processing failed, so it has no bytes any node could serve. The front doors
// answer it as a content state, not as a resolution failure.
var ErrPlaybackContentFailed = errors.New("content failed")

// PrepareArtifactFailedRefusal is the PrepareArtifact refusal an origin cell
// answers for an artifact whose upload or processing failed. The asking cell
// maps it to ErrPlaybackContentFailed.
const PrepareArtifactFailedRefusal = "artifact failed"

// ErrPlaybackContentNotReady reports that the requested clip, upload, or
// recording chapter exists but is still being produced, so no complete copy
// exists to serve. A node that holds the file while it is being written is not
// a copy. The front doors answer it as a retryable state with Retry-After.
var ErrPlaybackContentNotReady = errors.New("content not ready")

// PrepareArtifactNotReadyRefusal is the PrepareArtifact refusal an origin cell
// answers for an artifact that is still being produced. The asking cell maps it
// to ErrPlaybackContentNotReady.
const PrepareArtifactNotReadyRefusal = "artifact not ready"

// PlaybackContentNotReadyRetryAfter is the delay the front doors advise before
// a viewer retries content that is still being produced.
const PlaybackContentNotReadyRetryAfter = 5 * time.Second

// StoredArtifactInProduction reports whether a clip, upload, or recording
// chapter row is still being produced and nothing of it is stored yet
// (storage_location 'pending'). An upload being processed already has its
// source stored and plays from it. Recordings are left out: a recording in
// progress is served from its live source.
func StoredArtifactInProduction(artifactType, status, storageLocation string) bool {
	if artifacts.CanonicalByteKind(artifactType) == "dvr" {
		return false
	}
	if location := strings.ToLower(strings.TrimSpace(storageLocation)); location != "" && location != "pending" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "requested", "queued", "uploading", "completing", "processing", "finalizing":
		return true
	}
	return false
}

// ResolveContent determines content type and resolution strategy for a playback request.
func ResolveContent(ctx context.Context, input string) (*ContentResolution, error) {
	if input == "" {
		return nil, fmt.Errorf("empty input")
	}

	// 0. Chapter playback. Chapters are hidden VOD artifacts
	// (origin_type='dvr_chapter', library_visible=false) addressed by
	// the Commodore-minted chapter playback_id stored in
	// commodore.dvr_chapter_playback. Auth + tenant context inherit
	// from the parent DVR via the chapter row; viewer URLs use the
	// public playback_id, never the raw artifact_hash.
	if res := resolveChapterArtifactContent(ctx, input); res != nil {
		return res, nil
	}

	// 1. Artifact playback_id (clip/dvr/vod)
	if CommodoreClient != nil {
		if resp, err := CommodoreClient.ResolveArtifactPlaybackID(ctx, input); err == nil && resp.Found {
			contentType := strings.ToLower(strings.TrimSpace(resp.ContentType))
			switch contentType {
			case "clip", "dvr", "vod", "chapter":
			default:
				return nil, fmt.Errorf("invalid artifact content_type %q", resp.ContentType)
			}
			// InternalName must carry the Mist namespace prefix so that
			// downstream resolvers (resolveDVRViewerEndpoint,
			// ResolvePreparedLiveViewerEndpoint, USER_NEW policy lookups) see the same
			// stream identity Mist will see at PLAY_REWRITE time. DVR
			// playback uses dvr+<dvr_internal_name>; clip/VOD share
			// vod+<internal_name>. This mirrors what ResolveStream
			// (trigger-time resolution) returns.
			internalName := resp.InternalName
			switch contentType {
			case "dvr":
				internalName = "dvr+" + resp.InternalName
			case "clip", "vod", "chapter":
				internalName = "vod+" + resp.InternalName
			}
			res := &ContentResolution{
				ContentType: contentType, ContentId: input, TenantId: resp.TenantId, UserId: resp.UserId,
				StreamId: resp.StreamId, InternalName: internalName, ArtifactHash: resp.ArtifactHash,
				OriginClusterID: resp.OriginClusterId, ClusterPeers: resp.ClusterPeers,
				AuthorityClusterPeers:    resp.AuthorityClusterPeers,
				ParentStreamInternalName: resp.ParentStreamInternalName, RequiresAuth: resp.GetRequiresAuth(),
			}
			if resp.ArtifactHash != "" {
				if host, _ := state.DefaultManager().FindNodeByArtifactHash(resp.ArtifactHash); host != "" {
					res.FixedNode = host
					if loadBalancerInstance != nil {
						res.FixedNodeID = loadBalancerInstance.GetNodeIDByHost(host)
					}
				}
			}
			return res, nil
		}
	}

	// The web viewer can be opened from DVR registry rows that carry the
	// artifact hash. Normalize that hash through Commodore before routing;
	// chapter artifacts remain playback_id-only.
	if CommodoreClient != nil && isArtifactHashCandidate(input) {
		if resp, err := CommodoreClient.ResolveDVRHash(ctx, input); err == nil && resp.GetFound() {
			contentID := resp.GetPlaybackId()
			if contentID == "" {
				contentID = input
			}
			requiresAuth := false
			var artifactIdentity *commodorepb.ResolveArtifactInternalNameResponse
			if artifact, artErr := CommodoreClient.ResolveArtifactInternalName(ctx, resp.GetInternalName()); artErr == nil && artifact.GetFound() {
				artifactIdentity = artifact
				requiresAuth = artifact.GetRequiresAuth()
			}
			resolution := &ContentResolution{
				ContentType: "dvr", ContentId: contentID, TenantId: resp.GetTenantId(),
				StreamId: resp.GetStreamId(), InternalName: "dvr+" + resp.GetInternalName(),
				ArtifactHash: input, OriginClusterID: resp.GetOriginClusterId(), RequiresAuth: requiresAuth,
			}
			if artifactIdentity != nil {
				resolution.UserId = artifactIdentity.GetUserId()
				resolution.ClusterPeers = artifactIdentity.GetClusterPeers()
				resolution.AuthorityClusterPeers = artifactIdentity.GetAuthorityClusterPeers()
				resolution.ParentStreamInternalName = artifactIdentity.GetParentStreamInternalName()
			}
			return resolution, nil
		}
	}

	// 2. Live playback_id resolution.
	// This /play + gRPC ResolveViewerEndpoint path resolves live content
	// directly via Commodore and does not use the stream registry's stale-serve
	// — unlike the Mist PLAY_REWRITE path (control.ResolveStream). A Commodore/DB
	// outage therefore fails live resolution here. See docs/architecture/
	// foghorn-ha.md (media-plane resolve resilience) for the scope boundary.
	if CommodoreClient != nil {
		if resp, err := CommodoreClient.ResolvePlaybackID(ctx, input); err == nil && resp.InternalName != "" {
			return &ContentResolution{
				ContentType:           "live",
				ContentId:             input,
				TenantId:              resp.TenantId,
				StreamId:              resp.StreamId,
				InternalName:          resp.InternalName,
				IngestMode:            resp.GetIngestMode(),
				OriginClusterID:       resp.GetOriginClusterId(),
				ClusterPeers:          resp.ClusterPeers,
				AuthorityClusterPeers: resp.AuthorityClusterPeers,
				RequiresAuth:          resp.GetRequiresAuth(),
				ActiveIngestClusterID: resp.GetOriginClusterId(),
			}, nil
		}
	}

	return nil, ErrPlaybackContentNotFound
}

func isArtifactHashCandidate(input string) bool {
	if len(input) != 32 {
		return false
	}
	for _, ch := range input {
		if (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F') {
			continue
		}
		return false
	}
	return true
}

// ArtifactFederationClient is the subset of federation.FederationClient needed for cross-cluster artifact resolution.
type ArtifactFederationClient interface {
	PrepareArtifact(ctx context.Context, clusterID, addr string, req *foghornfederationpb.PrepareArtifactRequest) (*foghornfederationpb.PrepareArtifactResponse, error)
}

// PeerAddressResolver resolves gRPC addresses for peer clusters.
type PeerAddressResolver interface {
	GetPeerAddr(clusterID string) string
}

// RemoteArtifactLookup queries the federation cache for hot artifacts on peer edges.
type RemoteArtifactLookup interface {
	GetRemoteArtifacts(ctx context.Context, artifactHash string) ([]*RemoteArtifactInfo, error)
}

// RemoteArtifactInfo describes a hot artifact on a peer cluster's edge node.
type RemoteArtifactInfo struct {
	PeerCluster  string
	NodeID       string
	BaseURL      string
	SizeBytes    uint64
	AccessCount  uint32
	LastAccessed int64
	GeoLat       float64
	GeoLon       float64
}

// ClusterAllowsPrivatePulls reports whether a connected stream context's
// authority peers give the tenant current access to the cluster and allow it
// private sources there. A missing cluster, tenant or peer refuses.
func ClusterAllowsPrivatePulls(peers []*clusterpeerpb.TenantClusterPeer, tenantID, clusterID string) bool {
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return false
	}
	for _, peer := range peers {
		if peer.GetClusterId() != clusterID {
			continue
		}
		expiry := peer.GetAccessExpiresAt()
		if !peer.GetAccessActive() || peer.GetSubscriptionStatus() != "active" || (expiry != nil && !expiry.AsTime().After(time.Now())) {
			return false
		}
		return pullsource.PrivateSourceAllowed(tenantID, peer.GetOwnerTenantId(), peer.GetClusterClass(), peer.GetAllowPrivatePullSources())
	}
	return false
}

type PlaybackDependencies struct {
	DB                          *sql.DB
	LB                          *balancer.LoadBalancer
	GeoLat                      float64
	GeoLon                      float64
	FedClient                   ArtifactFederationClient // optional: for cross-cluster artifact resolution
	PeerResolver                PeerAddressResolver      // optional: resolves peer cluster addresses
	LocalClusterID              string                   // this cluster's ID
	RemoteArtifacts             RemoteArtifactLookup     // optional: hot artifact locations from peering
	OfficialClusterID           string
	ClusterPeers                []*clusterpeerpb.TenantClusterPeer
	AllowPlatformSharedPlayback bool
	LocalAuthority              bool
	// StoredMediaPlacement enforces the tenant's serving policy on stored media.
	// Storage affinity still ranks the candidates; policy only removes the ones
	// this tenant may not be served from, and final admission re-checks the
	// connection that actually arrives.
	StoredMediaPlacement ViewerPlacementPermitter
	StoredMediaPreparer  ViewerPlacementPreparer
	Protocol             string
	// StoredMediaPlacementRequired latches enforcement for this process. Once a
	// replica has installed the policy path it must never fall back to serving
	// stored media unfiltered, so a cleared permitter refuses instead of
	// reverting. It mirrors the live viewer path, where installing admission
	// likewise cannot be undone.
	StoredMediaPlacementRequired bool
}

// MistSourceNameForIngestMode returns the concrete Mist stream surface used
// when another MistServer pulls this stream via DTSC/source selection.
func MistSourceNameForIngestMode(internalName, ingestMode string) string {
	internalName = strings.TrimSpace(internalName)
	if internalName == "" {
		return ""
	}
	if strings.HasPrefix(internalName, "live+") ||
		strings.HasPrefix(internalName, "pull+") ||
		strings.HasPrefix(internalName, "dvr+") ||
		strings.HasPrefix(internalName, "vod+") ||
		strings.HasPrefix(internalName, "processing+") {
		return internalName
	}
	switch strings.TrimSpace(ingestMode) {
	case "pull":
		return "pull+" + internalName
	case "mist_native":
		return internalName
	default:
		return "live+" + internalName
	}
}

// MistSourceNameFromObservedStream preserves a concrete bare Mist stream name
// observed from Helmsman while keeping wildcard push names on live+.
func MistSourceNameFromObservedStream(streamName string) string {
	streamName = strings.TrimSpace(streamName)
	if streamName == "" {
		return ""
	}
	if !strings.Contains(streamName, "+") {
		return streamName
	}
	return MistSourceNameForIngestMode(streamName, "")
}

// ResolveArtifactPlayback resolves playback endpoints for any artifact (clip/dvr/vod) using playback ID
func ResolveArtifactPlayback(ctx context.Context, deps *PlaybackDependencies, playbackID string) (*sharedpb.ViewerEndpointResponse, error) {
	if deps.DB == nil {
		return nil, fmt.Errorf("database not available")
	}
	if playbackID == "" {
		return nil, fmt.Errorf("playback_id is required")
	}
	if CommodoreClient == nil {
		return nil, fmt.Errorf("commodore client not available")
	}

	// Chapter playback IDs resolve before the generic VOD registry path
	// because chapter artifacts inherit auth + stream context from the
	// parent DVR even though Commodore also keeps a hidden VOD registry row.
	if artifactResp, ok := resolveChapterArtifactPlaybackResp(ctx, playbackID); ok {
		return resolveArtifactPlaybackWithResp(ctx, deps, playbackID, artifactResp, true)
	}

	artifactResp, err := CommodoreClient.ResolveArtifactPlaybackID(ctx, playbackID)
	if err != nil {
		return nil, fmt.Errorf("resolve artifact playback id: %w", err)
	}
	if !artifactResp.Found || artifactResp.ArtifactHash == "" || artifactResp.ContentType == "" {
		return nil, ErrPlaybackContentNotFound
	}
	return resolveArtifactPlaybackWithResp(ctx, deps, playbackID, artifactResp, true)
}

// ResolveArtifactPlaybackWithIdentity routes an artifact from an identity that
// has already been authorized by the caller. It never re-resolves catalog or
// descriptive metadata through Commodore, so a verified local authority stays
// a genuinely local media request path during a control-plane outage.
func ResolveArtifactPlaybackWithIdentity(ctx context.Context, deps *PlaybackDependencies, playbackID string, artifactResp *commodorepb.ResolveArtifactPlaybackIDResponse) (*sharedpb.ViewerEndpointResponse, error) {
	return resolveArtifactPlaybackWithResp(ctx, deps, playbackID, artifactResp, false)
}

// resolveArtifactPlaybackWithResp completes the artifact playback
// resolution from a pre-resolved artifactResp (Commodore-backed or
// chapter-synthesized).
func resolveArtifactPlaybackWithResp(ctx context.Context, deps *PlaybackDependencies, playbackID string, artifactResp *commodorepb.ResolveArtifactPlaybackIDResponse, allowConnectedMetadata bool) (*sharedpb.ViewerEndpointResponse, error) {
	if artifactResp == nil {
		return nil, ErrPlaybackContentNotFound
	}
	if artifactResp.TenantId == "" {
		return nil, fmt.Errorf("tenant_id missing for artifact")
	}

	contentType := strings.ToLower(strings.TrimSpace(artifactResp.ContentType))
	artifactType := artifacts.CanonicalByteKind(contentType)
	tenantID := artifactResp.TenantId
	originClusterID := artifactResp.GetOriginClusterId()
	allowedClusters := artifactResp.GetClusterPeers()

	// Query foghorn.artifacts for lifecycle state
	var internalName string
	var status string
	var durationSeconds sql.NullInt64
	var sizeBytes sql.NullInt64
	var createdAt sql.NullTime
	var format sql.NullString
	var storageLocation string
	var syncStatus string
	var hasThumbnails bool
	var authoritativeCluster string
	// The thumbnail SERVING cluster is recorded separately from the artifact's byte-storage cluster: new thumbnails
	// land on the artifact's origin cluster, but older rows may name a different cluster than the bytes. Read it
	// separately so the thumbnail URL points at the Chandler that actually holds it, while authoritativeCluster stays
	// the byte-placement / authorization cluster. NULL falls back to storage/origin (legacy rows).
	var thumbnailServingCluster sql.NullString

	row, err := foghorndb.New(deps.DB).GetPlaybackArtifact(ctx, foghorndb.GetPlaybackArtifactParams{
		ArtifactHash: artifactResp.ArtifactHash, ArtifactType: artifactType, TenantID: tenantID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if isRemoteOriginCluster(originClusterID, deps) && deps.FedClient != nil {
				return resolveRemoteArtifactWithMetadata(ctx, deps, playbackID, artifactResp.ArtifactHash, originClusterID, artifactType, tenantID, allowedClusters, artifactResp, allowConnectedMetadata)
			}
			return nil, fmt.Errorf("%s: %w", contentType, ErrPlaybackContentNotFound)
		}
		return nil, fmt.Errorf("failed to query artifact: %w", err)
	}
	internalName = row.InternalName
	status = row.Status.String
	durationSeconds = sql.NullInt64{Int64: int64(row.DurationSeconds.Int32), Valid: row.DurationSeconds.Valid}
	sizeBytes = row.SizeBytes
	createdAt = row.CreatedAt
	format = row.Format
	storageLocation = row.StorageLocation
	syncStatus = row.SyncStatus
	hasThumbnails = row.HasThumbnails
	authoritativeCluster = row.AuthoritativeCluster
	thumbnailServingCluster = sql.NullString{String: row.ThumbnailServingCluster, Valid: row.ThumbnailServingCluster != ""}

	// Front-door reauthorization: an adopted cross-cluster pointer row persists
	// in foghorn.artifacts after the tenant's peer set changes, and the serve
	// paths below (warm nodes, S3/synced, federation) would otherwise trust it.
	// Re-check the authoritative byte cluster (storage_cluster_id, else
	// origin_cluster_id) against the cluster_peers Commodore enriches per
	// request, so a revoked peer stops serving on the next resolve. Local bytes
	// still require the operation-scoped platform-shared or tenant grant policy;
	// the federation branch re-checks the origin/redirect downstream.
	allowPlatformShared := true
	grantPeers := allowedClusters
	if !allowConnectedMetadata {
		allowPlatformShared = deps.AllowPlatformSharedPlayback
		// Reachability filters candidate discovery, not the signed entitlement
		// to read a warm local copy whose origin is temporarily disconnected.
		grantPeers = artifactResp.GetAuthorityClusterPeers()
	}
	if !authoritativeClusterServable(authoritativeCluster, tenantID, grantPeers, allowPlatformShared) {
		return nil, fmt.Errorf("%s authoritative cluster %q not authorized for tenant", contentType, strings.TrimSpace(authoritativeCluster))
	}
	if strings.EqualFold(strings.TrimSpace(status), "failed") {
		return nil, fmt.Errorf("%s %s: %w", contentType, artifactResp.ArtifactHash, ErrPlaybackContentFailed)
	}
	// The node producing the artifact reports the file it is still writing, and a
	// finalize retry replaces that file, so neither the warm inventory nor its
	// absence says anything about playability until the row is ready.
	if StoredArtifactInProduction(artifactType, status, storageLocation) {
		return nil, fmt.Errorf("%s %s is %s: %w", contentType, artifactResp.ArtifactHash, strings.TrimSpace(status), ErrPlaybackContentNotReady)
	}

	// Warm-node routing authority is the in-memory inventory ONLY: FindNodesByArtifactHash excludes
	// inactive nodes, nodes whose ArtifactInventoryReady cordon is down, and non-present copies. There is
	// deliberately NO fallback to foghorn.artifact_nodes — that durable projection has no readiness or
	// completeness gate, so routing through it would resurrect exactly the copies the cordon suppresses
	// (incomplete scans, copies dropped by a healthy scan pending the stale sweep, incomplete DVR origins).
	// When no ready warm copy exists, the cold path below (S3/synced) or federation serves it instead.
	var artifactNodes []state.ArtifactNodeInfo
	if manager := state.DefaultManager(); manager != nil {
		artifactNodes = manager.FindNodesByArtifactHash(artifactResp.ArtifactHash)
	}
	if len(artifactNodes) == 0 {
		// No client redirect to a peer's hot copy. Cross-cluster artifacts are
		// adopted as a local pointer row at the front door (resolveRemoteArtifact
		// below / STREAM_SOURCE) and served through the local
		// Mist→Helmsman→RelayResolve path, which handles S3 vs peer-relay the
		// same as intra-cluster. Remote artifact ads may inform scoring, but they
		// must not produce a client-facing /play redirect — that bypasses the
		// adopt-then-serve-locally model.

		// No warm nodes. The read-through artifact relay streams from S3
		// on demand, so we don't gate playback on local copy — pick any
		// storage-capable edge and let Mist STREAM_SOURCE → Helmsman
		// relay → block cache materialize the bytes on first viewer
		// request.
		location := strings.ToLower(strings.TrimSpace(storageLocation))
		sync := strings.ToLower(strings.TrimSpace(syncStatus))
		if sync == "synced" || location == "s3" || localOriginRelayable(ctx, deps, artifactResp.ArtifactHash, originClusterID) {
			lbctx := context.WithValue(ctx, ctxkeys.KeyCapability, "edge,storage")
			if tenantID != "" {
				lbctx = context.WithValue(lbctx, ctxkeys.KeyClusterServeScope, NewClusterServeScope(tenantID, deps.OfficialClusterID, allowedClusters, allowPlatformShared))
			}
			nodes, lbErr := deps.LB.GetTopNodesWithScores(lbctx, "", deps.GeoLat, deps.GeoLon, make(map[string]int), "", 5, false)
			if (lbErr != nil || len(nodes) == 0) && deps.StoredMediaPreparer == nil {
				return nil, fmt.Errorf("no suitable edge for cold artifact playback: %w", lbErr)
			}
			coldRanked := rankNodeScoresForArtifact(nodes, deps.GeoLat, deps.GeoLon)
			artifactNodes = coldRanked
		} else if isRemoteOriginCluster(originClusterID, deps) && deps.FedClient != nil {
			// Federation fallback: artifact exists locally but not on any node and not in S3
			return resolveRemoteArtifactWithMetadata(ctx, deps, playbackID, artifactResp.ArtifactHash, originClusterID, artifactType, tenantID, allowedClusters, artifactResp, allowConnectedMetadata)
		} else {
			return nil, fmt.Errorf("storage node unknown: no node assignment found")
		}
	}

	streamID := artifactResp.StreamId
	streamInternalName := ""
	title := ""
	description := ""
	clipDurationMs := int64(0)
	resolvedPlaybackID := playbackID

	switch {
	case !allowConnectedMetadata:
		// The signed authority contains the complete routing identity. Title,
		// description, and legacy catalog aliases are optional presentation
		// metadata and must not turn a local playback decision into a central
		// request-path dependency.
	case contentType == "clip":
		if resp, err := CommodoreClient.ResolveClipHash(ctx, artifactResp.ArtifactHash); err == nil && resp.Found {
			if resp.TenantId != "" {
				tenantID = resp.TenantId
			}
			if resp.StreamId != "" {
				streamID = resp.StreamId
			}
			if resp.InternalName != "" {
				internalName = resp.InternalName
			}
			title = resp.Title
			description = resp.Description
			clipDurationMs = resp.Duration
			if resp.PlaybackId != "" {
				resolvedPlaybackID = resp.PlaybackId
			}
		}
	case contentType == "dvr":
		if resp, err := CommodoreClient.ResolveDVRHash(ctx, artifactResp.ArtifactHash); err == nil && resp.Found {
			if resp.TenantId != "" {
				tenantID = resp.TenantId
			}
			if resp.StreamId != "" {
				streamID = resp.StreamId
			}
			streamInternalName = resp.GetStreamInternalName()
			if resp.PlaybackId != "" {
				resolvedPlaybackID = resp.PlaybackId
			}
		}
	case contentType == "vod" || contentType == "chapter":
		if resp, err := CommodoreClient.ResolveVodHash(ctx, artifactResp.ArtifactHash); err == nil && resp.Found {
			if resp.TenantId != "" {
				tenantID = resp.TenantId
			}
			title = resp.Title
			description = resp.Description
			if resp.PlaybackId != "" {
				resolvedPlaybackID = resp.PlaybackId
			}
		}
	}

	artifactNodes, preparedEndpoint, placementErr := placeStoredMedia(ctx, deps, tenantID, internalName, resolvedPlaybackID, artifactResp.ArtifactHash, artifactNodes)
	if placementErr != nil {
		return nil, placementErr
	}
	rankedNodes := rankArtifactNodes(artifactNodes, deps.GeoLat, deps.GeoLon, 5)
	if len(rankedNodes) == 0 && preparedEndpoint == nil {
		return nil, fmt.Errorf("storage node outputs not available")
	}

	var endpoints []*sharedpb.ViewerEndpoint
	if preparedEndpoint != nil {
		endpoints = append(endpoints, preparedEndpoint)
	}
	for _, node := range rankedNodes {
		nodeOutputs, exists := GetNodeOutputs(node.NodeID)
		if !exists || nodeOutputs.Outputs == nil {
			continue
		}

		// Build URLs using playback ID (MistServer resolves via PLAY_REWRITE trigger)
		var protocol, endpointURL string
		formatValue := ""
		if format.Valid {
			formatValue = format.String
		}
		protocol, endpointURL = selectPrimaryArtifactOutput(nodeOutputs.Outputs, nodeOutputs.BaseURL, resolvedPlaybackID, formatValue)
		if endpointURL == "" {
			endpointURL = EnsureTrailingSlash(nodeOutputs.BaseURL) + resolvedPlaybackID + ".html"
			protocol = "html"
		}

		geoDistance := 0.0
		if geo.IsValidLatLon(deps.GeoLat, deps.GeoLon) && geo.IsValidLatLon(node.GeoLatitude, node.GeoLongitude) {
			geoDistance = CalculateGeoDistance(deps.GeoLat, deps.GeoLon, node.GeoLatitude, node.GeoLongitude)
		}

		endpoints = append(endpoints, &sharedpb.ViewerEndpoint{
			NodeId:      node.NodeID,
			BaseUrl:     nodeOutputs.BaseURL,
			Protocol:    protocol,
			Url:         endpointURL,
			GeoDistance: geoDistance,
			LoadScore:   float64(node.Score),
			Outputs:     BuildAdvertisedPlaybackOutputs(nodeOutputs.BaseURL, nodeOutputs.Outputs, resolvedPlaybackID, false),
		})
	}

	if len(endpoints) == 0 {
		return nil, fmt.Errorf("storage node outputs not available")
	}

	metadata := &sharedpb.PlaybackMetadata{
		Status:    status,
		IsLive:    contentType == "dvr" && status == "recording",
		TenantId:  tenantID,
		ContentId: resolvedPlaybackID,
		// Routing uses artifactType (chapters are stored as VOD bytes), but playback identity is
		// the caller-visible contentType. Keeping the distinction here prevents every transport
		// from having to repair chapter metadata independently.
		ContentType: contentType,
	}
	if streamID != "" {
		metadata.StreamId = &streamID
	}
	if contentType == "dvr" {
		metadata.DvrStatus = status
	}
	if contentType == "clip" && internalName != "" {
		metadata.ClipSource = &internalName
	}
	if title != "" {
		metadata.Title = &title
	}
	if description != "" {
		metadata.Description = &description
	}
	if contentType == "clip" && clipDurationMs > 0 {
		d := int32(clipDurationMs / 1000)
		metadata.DurationSeconds = &d
	} else if durationSeconds.Valid {
		d := int32(durationSeconds.Int64)
		metadata.DurationSeconds = &d
	}
	if sizeBytes.Valid {
		metadata.RecordingSizeBytes = &sizeBytes.Int64
	}
	if createdAt.Valid {
		metadata.CreatedAt = timestamppb.New(createdAt.Time)
	}
	if format.Valid && format.String != "" {
		metadata.Format = &format.String
	}
	// Chapter artifacts are stored as hidden VOD rows but are produced through
	// the chapter finalization processing pipeline that emits
	// thumbnail/sprite assets the same way DVR/clip does. Expose them
	// on chapter playback so the player has a poster/storyboard.
	if hasThumbnails && (contentType == "dvr" || contentType == "clip" || contentType == "vod" || contentType == "chapter") {
		// Serve from the Chandler of the authoritative thumbnail serving cluster
		// (thumbnail_serving_cluster_id, falling back to storage/origin for legacy
		// rows), NOT the byte-storage cluster, which can differ for a BYOC/cross-cell
		// artifact. Same fail-closed rule as the live path: a KNOWN serving cluster
		// that cannot be mapped yields NO thumbnail (not a wrong-cell local URL); an
		// empty/unknown cluster only falls back to the local Chandler under an
		// explicit single-cell origin.
		servingCluster := ""
		if thumbnailServingCluster.Valid {
			servingCluster = thumbnailServingCluster.String
		}
		chandlerBase := resolveThumbnailChandlerBase(servingCluster)
		metadata.ThumbnailAssets = buildThumbnailAssets(chandlerBase, artifactResp.ArtifactHash)
	}
	if metadata.ThumbnailAssets == nil && contentType == "dvr" && streamID != "" && streamInternalName != "" {
		// The parent stream's live poster lives on the ingest cell that created this DVR
		// (origin_cluster_id); reuse it so a cross-cell DVR poster names the right Chandler.
		chandlerBase := resolveThumbnailChandlerBase(artifactResp.GetOriginClusterId())
		metadata.ThumbnailAssets = buildPosterThumbnailAssets(chandlerBase, streamID)
	}

	response := &sharedpb.ViewerEndpointResponse{Primary: endpoints[0], Fallbacks: endpoints[1:], Metadata: metadata}
	reservationStream := internalName
	if reservationStream == "" {
		reservationStream = artifactResp.ArtifactHash
	}
	return reserveArtifactPlaybackResponse(ctx, response, reservationStream)
}

// rankNodeScoresForArtifact projects load-balancer node candidates
// into the ArtifactNodeInfo shape so the cold-artifact resolution path
// can hand off to the same endpoint-building code as warm playback.
// Used when sync_status='synced' / location='s3' and no warm copies
// exist — Helmsman's relay+blockcache pulls bytes from S3 on demand.
// ErrStoredMediaPlacementUnavailable reports that the tenant's serving policy
// permits none of the destinations holding or able to fetch this artifact. It is
// a policy refusal, not a missing artifact, and callers surface it as such.
var ErrStoredMediaPlacementUnavailable = errors.New("no permitted playback destination is available for stored media")

// placeStoredMedia keeps storage affinity as the ranking and lets the
// signed serving policy decide eligibility. Placement is evaluated once for the
// artifact, then intersected with the candidates storage produced, so a tenant
// that excludes a cluster is never redirected there even when the bytes are
// warm on it. A permitted destination absent from local inventory is prepared
// globally. Final admission re-checks the connection that actually arrives.
func placeStoredMedia(ctx context.Context, deps *PlaybackDependencies, tenantID, internalName, playbackID, artifactHash string, nodes []state.ArtifactNodeInfo) ([]state.ArtifactNodeInfo, *sharedpb.ViewerEndpoint, error) {
	if deps == nil {
		return nodes, nil, nil
	}
	if deps.StoredMediaPlacement == nil {
		if deps.StoredMediaPlacementRequired {
			return nil, nil, ErrStoredMediaPlacementUnavailable
		}
		return nodes, nil, nil
	}
	protocol := "hls"
	if deps.Protocol != "" {
		protocol = mist.PlaybackProtocol(deps.Protocol)
		if protocol == "" {
			return nil, nil, ErrInvalidViewerProtocol
		}
	}
	request := ViewerPlacementRequest{
		TenantID: tenantID, ArtifactHash: artifactHash, InternalName: mist.ExtractInternalName(internalName),
		PlaybackID: playbackID, Protocol: protocol, Location: ViewerPlacementLocation(deps.GeoLat, deps.GeoLon),
	}
	permission, err := deps.StoredMediaPlacement.PermitViewer(ctx, request)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrStoredMediaPlacementUnavailable, err)
	}
	if permission.ObjectID == "" || !time.Now().Before(permission.ExpiresAt) {
		return nil, nil, ErrStoredMediaPlacementUnavailable
	}
	permitted := make([]state.ArtifactNodeInfo, 0, len(nodes))
	for _, node := range nodes {
		if permission.Permits(node.ClusterID, node.NodeID) {
			permitted = append(permitted, node)
		}
	}
	if len(permitted) == 0 {
		// A preferred cell may have no local warm copy at this coordinator.
		// Prepare the policy-selected destination, whose existing artifact relay
		// resolves the bytes. Never substitute a local node the policy refused.
		if deps.StoredMediaPreparer == nil {
			return nil, nil, fmt.Errorf("%w: storage candidates and policy destinations do not intersect", ErrStoredMediaPlacementUnavailable)
		}
		prepared, attemptID, err := resolvePreparedViewerEndpoint(ctx, deps.StoredMediaPreparer, request, permission.ObjectID, "")
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", ErrStoredMediaPlacementUnavailable, err)
		}
		AppendEndpointViewerSession(prepared.Primary, attemptID)
		for name, output := range prepared.Primary.Outputs {
			output.Capabilities = BuildOutputCapabilities(name, false)
		}
		return nil, prepared.Primary, nil
	}
	return permitted, nil, nil
}

func rankNodeScoresForArtifact(nodes []balancer.NodeWithScore, viewerLat, viewerLon float64) []state.ArtifactNodeInfo {
	out := make([]state.ArtifactNodeInfo, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, state.ArtifactNodeInfo{
			NodeID:       n.NodeID,
			Host:         n.Host,
			ClusterID:    n.ClusterID,
			Score:        int64(n.Score),
			GeoLatitude:  n.GeoLatitude,
			GeoLongitude: n.GeoLongitude,
		})
	}
	return rankArtifactNodes(out, viewerLat, viewerLon, 5)
}

func playbackArtifactTypeToProto(artifactType string) ipcpb.ArtifactEvent_ArtifactType {
	switch artifacts.CanonicalByteKind(artifactType) {
	case "clip":
		return ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP
	case "dvr":
		return ipcpb.ArtifactEvent_ARTIFACT_TYPE_DVR
	case "vod":
		return ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD
	default:
		return ipcpb.ArtifactEvent_ARTIFACT_TYPE_UNSPECIFIED
	}
}

func rankArtifactNodes(nodes []state.ArtifactNodeInfo, viewerLat, viewerLon float64, maxNodes int) []state.ArtifactNodeInfo {
	if len(nodes) == 0 {
		return nil
	}
	ranked := append([]state.ArtifactNodeInfo(nil), nodes...)
	useGeo := viewerLat != 0 || viewerLon != 0
	sort.Slice(ranked, func(i, j int) bool {
		if useGeo {
			di := artifactGeoDistance(viewerLat, viewerLon, ranked[i])
			dj := artifactGeoDistance(viewerLat, viewerLon, ranked[j])
			if di != dj {
				return di < dj
			}
		}
		if ranked[i].Score != ranked[j].Score {
			return ranked[i].Score > ranked[j].Score
		}
		return ranked[i].NodeID < ranked[j].NodeID
	})
	if maxNodes > 0 && len(ranked) > maxNodes {
		return ranked[:maxNodes]
	}
	return ranked
}

func artifactGeoDistance(viewerLat, viewerLon float64, node state.ArtifactNodeInfo) float64 {
	if node.GeoLatitude == 0 && node.GeoLongitude == 0 {
		return math.MaxFloat64
	}
	return CalculateGeoDistance(viewerLat, viewerLon, node.GeoLatitude, node.GeoLongitude)
}

func selectPrimaryArtifactOutput(outputs map[string]any, baseURL, playbackID, format string) (string, string) {
	if outputs == nil {
		return "", ""
	}
	for _, key := range preferredArtifactOutputKeys(format) {
		raw, ok := outputs[key]
		if !ok {
			continue
		}
		if u := ResolveTemplateURL(raw, baseURL, playbackID); u != "" {
			return strings.ToLower(key), u
		}
	}
	return "", ""
}

func preferredArtifactOutputKeys(format string) []string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "m3u8":
		return []string{"HLS", "DASH", "CMAF", "HDS"}
	case "mp4":
		return []string{"HTTP", "MP4", "HLS", "DASH", "CMAF"}
	case "webm":
		return []string{"HTTP", "WEBM", "HLS", "DASH", "CMAF"}
	default:
		return []string{"HTTP", "HLS", "DASH", "CMAF"}
	}
}

// resolveThumbnailChandlerBase picks the Chandler base URL that serves a thumbnail whose serving cell is servingClusterID.
// It is the single fail-closed rule for BOTH live thumbnails (servingClusterID = the ingest cell that locally minted
// them) and durable artifact thumbnails (servingClusterID = thumbnail_serving_cluster_id). The URL must name the cell
// whose S3 actually holds the object, never the tenant's byte-storage or this viewer's local cell — a cross-cell
// mismatch would 404.
//
// A KNOWN serving cluster that cannot be mapped to a Chandler returns "" — no thumbnail — rather than a wrong-cell local
// URL.
//
// An EMPTY serving cluster is NOT proof of a single-cell deployment: it can equally be unresolved authority (a legacy
// row, or a resolve that could not name the cell). Falling back to the local Chandler is therefore correct ONLY when
// this deployment explicitly serves every asset from one local origin (CHANDLER_BASE_URL — the single-cluster /
// local-nginx model). In a managed multi-cell deployment an empty cluster means unknown authority, so return "" (no
// thumbnail) rather than manufacture a wrong-cell local URL.
func resolveThumbnailChandlerBase(servingClusterID string) string {
	if servingClusterID != "" {
		return getChandlerBaseURLForCluster(servingClusterID)
	}
	if explicitLocalChandlerConfigured() {
		return getChandlerBaseURL()
	}
	return ""
}

func buildThumbnailAssets(chandlerBase, assetKey string) *sharedpb.ThumbnailAssets {
	if chandlerBase == "" || assetKey == "" {
		return nil
	}
	// The served path is /assets/{assetKey}/{file}: Chandler's SOLE public route, which it serves deterministically
	// (thumbnails/{assetKey}/{file}) with no per-request resolver. A fixed, resolver-free path is what makes a URL
	// producer and the media-cell Chandler compatible at REQUEST TIME regardless of their relative versions — neither
	// can emit or receive a path the other cannot serve. (Install-time ordering is separate: the planner still brings
	// the in-cell Foghorn up before Chandler to establish Chandler's readiness sentinel.) chandlerBase is this asset's
	// serving-cluster hostname (cluster safety is in the host). See docs/architecture/thumbnails.md.
	base := strings.TrimRight(chandlerBase, "/") + "/assets/" + assetKey
	return &sharedpb.ThumbnailAssets{
		PosterUrl:    base + "/poster.jpg",
		SpriteVttUrl: base + "/sprite.vtt",
		SpriteJpgUrl: base + "/sprite.jpg",
		AssetKey:     assetKey,
	}
}

func buildPosterThumbnailAssets(chandlerBase, assetKey string) *sharedpb.ThumbnailAssets {
	if chandlerBase == "" || assetKey == "" {
		return nil
	}
	base := strings.TrimRight(chandlerBase, "/") + "/assets/" + assetKey
	return &sharedpb.ThumbnailAssets{
		PosterUrl: base + "/poster.jpg",
		AssetKey:  assetKey,
	}
}

type dvrThumbnailTarget struct {
	artifactHash         string
	tenantID             sql.NullString
	authoritativeCluster sql.NullString
	hasThumbnails        bool
}

func resolveDVRThumbnailTarget(ctx context.Context, conn foghorndb.DBTX, token string) (dvrThumbnailTarget, error) {
	var target dvrThumbnailTarget
	if conn == nil || token == "" {
		return target, sql.ErrNoRows
	}

	q := foghorndb.New(conn)
	row, err := q.GetDVRThumbnailTargetByInternalName(ctx, sql.NullString{String: token, Valid: true})
	if err == nil {
		target = dvrThumbnailTarget{
			artifactHash: row.ArtifactHash, tenantID: sql.NullString{String: row.TenantID, Valid: true},
			authoritativeCluster: sql.NullString{String: row.AuthoritativeCluster, Valid: row.AuthoritativeCluster != ""}, hasThumbnails: row.HasThumbnails,
		}
		return target, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return target, err
	}

	chapter, err := q.GetDVRThumbnailTargetByChapterID(ctx, token)
	if err == nil {
		target = dvrThumbnailTarget{
			artifactHash: chapter.ArtifactHash, tenantID: sql.NullString{String: chapter.TenantID, Valid: true},
			authoritativeCluster: sql.NullString{String: chapter.AuthoritativeCluster, Valid: chapter.AuthoritativeCluster != ""}, hasThumbnails: chapter.HasThumbnails,
		}
	}
	return target, err
}

// WithViewerSession returns a copy of a resolved playback with its one FrameWorks playback session
// stamped on every URL. A prepared destination already reserved the viewer under its attempt ID
// and stamped that endpoint, so an issued session any endpoint carries is kept; otherwise a new
// session is issued. The response is copied because endpoint catalogs can be shared between
// resolutions, and a session belongs to exactly one.
func WithViewerSession(resp *sharedpb.ViewerEndpointResponse) (*sharedpb.ViewerEndpointResponse, error) {
	if resp == nil || resp.GetPrimary() == nil {
		return resp, nil
	}
	sessionID := ""
	for _, endpoint := range append([]*sharedpb.ViewerEndpoint{resp.GetPrimary()}, resp.GetFallbacks()...) {
		if sessionID = mist.ViewerSessionID(endpoint.GetUrl()); sessionID != "" {
			break
		}
	}
	if sessionID == "" {
		issued, err := mist.NewViewerSessionID()
		if err != nil {
			return nil, fmt.Errorf("issue playback session: %w", err)
		}
		sessionID = issued
	}
	stamped, ok := proto.Clone(resp).(*sharedpb.ViewerEndpointResponse)
	if !ok {
		return nil, errors.New("invalid playback response")
	}
	AppendViewerSession(stamped, sessionID)
	return stamped, nil
}

// AppendViewerSession stamps a playback session on every URL of a response.
func AppendViewerSession(resp *sharedpb.ViewerEndpointResponse, sessionID string) {
	if resp == nil || sessionID == "" {
		return
	}
	AppendEndpointViewerSession(resp.Primary, sessionID)
	for _, endpoint := range resp.Fallbacks {
		AppendEndpointViewerSession(endpoint, sessionID)
	}
}

// AppendEndpointViewerSession stamps a playback session on an endpoint and all its outputs.
func AppendEndpointViewerSession(endpoint *sharedpb.ViewerEndpoint, sessionID string) {
	if endpoint == nil {
		return
	}
	endpoint.Url = AppendViewerSessionParam(endpoint.GetUrl(), sessionID)
	for _, output := range endpoint.GetOutputs() {
		if output != nil {
			output.Url = AppendViewerSessionParam(output.GetUrl(), sessionID)
		}
	}
}

// AppendViewerSessionParam stamps a playback session on one playback URL as Mist's session
// token, which Mist carries into every manifest and segment URL of the playback.
func AppendViewerSessionParam(rawURL, sessionID string) string {
	if sessionID == "" || rawURL == "" {
		return rawURL
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	query := parsedURL.Query()
	query.Set(mist.ViewerSessionParam, sessionID)
	parsedURL.RawQuery = query.Encode()
	return parsedURL.String()
}

// EnsureTrailingSlash adds a trailing slash if not present.
func EnsureTrailingSlash(s string) string {
	if !strings.HasSuffix(s, "/") {
		return s + "/"
	}
	return s
}

func canonicalMistOutputBaseURL(baseURL string, rawOutputs map[string]any, streamName string) string {
	base := strings.TrimSpace(baseURL)
	if isValidMistOutputBaseURL(base) {
		return EnsureTrailingSlash(base)
	}
	if raw, ok := findOutputRaw(rawOutputs, "HTTP"); ok {
		if derived := baseFromResolvedMistOutput(ResolveTemplateURL(raw, "", streamName)); derived != "" {
			return derived
		}
	}
	return EnsureTrailingSlash(base)
}

func isValidMistOutputBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host != "" && host != "http" && host != "https"
}

func baseFromResolvedMistOutput(raw string) string {
	resolved := strings.TrimSpace(strings.Trim(raw, "[]\""))
	if resolved == "" {
		return ""
	}
	if strings.HasPrefix(resolved, "//") {
		resolved = "https:" + resolved
	}
	u, err := url.Parse(resolved)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || host == "http" || host == "https" {
		return ""
	}
	u.RawQuery = ""
	u.Fragment = ""
	if !strings.HasSuffix(u.Path, "/") {
		if idx := strings.LastIndex(u.Path, "/"); idx >= 0 {
			u.Path = u.Path[:idx+1]
		} else {
			u.Path = "/"
		}
	}
	return EnsureTrailingSlash(u.String())
}

// ExtractPublicHostFromOutputs extracts the public hostname:port from MistServer outputs.
// MistServer outputs like HLS contain the actual public-facing host (e.g., "localhost:18090")
// while WebRTC uses "HOST" placeholder. This function extracts the public host from outputs
// that already contain it, so we can use it for HOST replacement.
func ExtractPublicHostFromOutputs(outputs map[string]any) string {
	// Try to extract from HLS, HTTP, or other outputs that typically have full URLs
	for _, keys := range [][]string{
		{"HLS", "HLS (TS)"},
		{"HTTP", "MP4", "MP4 progressive"},
		{"CMAF", "HLS (CMAF)"},
		{"HDS", "Flash Dynamic (HDS)"},
	} {
		raw, ok := findOutputRaw(outputs, keys...)
		if !ok {
			continue
		}
		var s string
		switch v := raw.(type) {
		case string:
			s = v
		case []any:
			if len(v) > 0 {
				if ss, ok := v[0].(string); ok {
					s = ss
				}
			}
		}
		if s == "" {
			continue
		}
		// Parse URL patterns like "//["localhost:18090]/view/..." or "//localhost:18090/..."
		s = strings.Trim(s, "[]\"")
		// Handle protocol-relative URLs
		if strings.HasPrefix(s, "//") {
			s = "http:" + s
		}
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			return u.Host
		}
	}
	return ""
}

func findOutputRaw(outputs map[string]any, keys ...string) (any, bool) {
	for _, key := range keys {
		if raw, ok := outputs[key]; ok {
			return raw, true
		}
	}
	for outputKey, raw := range outputs {
		for _, key := range keys {
			if strings.EqualFold(outputKey, key) {
				return raw, true
			}
		}
	}
	return nil, false
}

func hostOnlyForMistTemplate(value string) string {
	host := strings.TrimSpace(value)
	if host == "" {
		return ""
	}
	if strings.HasPrefix(host, "//") {
		host = "http:" + host
	}
	if u, err := url.Parse(host); err == nil && u.Host != "" {
		host = u.Host
	}
	if before, _, ok := strings.Cut(host, "/"); ok {
		host = before
	}
	if before, _, ok := strings.Cut(host, "?"); ok {
		host = before
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		return strings.Trim(h, "[]")
	}
	return strings.Trim(host, "[]")
}

// ResolveTemplateURL replaces placeholders in Mist outputs ($ for stream name, HOST for hostname)
func ResolveTemplateURL(raw any, baseURL, streamName string) string {
	return ResolveTemplateURLWithHost(raw, baseURL, streamName, "")
}

func ResolveTemplateURLWithHost(raw any, baseURL, streamName string, hostOverride string) string {
	var s string
	switch v := raw.(type) {
	case string:
		s = v
	case []any:
		if len(v) > 0 {
			if ss, ok := v[0].(string); ok {
				s = ss
			}
		}
	default:
		return ""
	}
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "$", streamName)
	if strings.Contains(s, "HOST") {
		host := hostOnlyForMistTemplate(hostOverride)
		if host == "" {
			host = hostOnlyForMistTemplate(baseURL)
		}
		if host == "" {
			return ""
		}
		s = strings.ReplaceAll(s, "HOST", host)
	}
	s = strings.Trim(s, "[]\"")
	return s
}

func toWebSocketURL(rawURL string, secureDefault bool) string {
	if rawURL == "" {
		return ""
	}
	if strings.HasPrefix(rawURL, "ws://") || strings.HasPrefix(rawURL, "wss://") {
		return rawURL
	}
	if strings.HasPrefix(rawURL, "//") {
		if secureDefault {
			return "wss:" + rawURL
		}
		return "ws:" + rawURL
	}
	if rest, ok := strings.CutPrefix(rawURL, "https://"); ok {
		return "wss://" + rest
	}
	if rest, ok := strings.CutPrefix(rawURL, "http://"); ok {
		return "ws://" + rest
	}
	return rawURL
}

func addResolvedOutput(outputs map[string]*sharedpb.OutputEndpoint, rawOutputs map[string]any, protocol string, base string, streamName string, isLive bool, keys ...string) bool {
	raw, ok := findOutputRaw(rawOutputs, keys...)
	if !ok {
		return false
	}
	u := ResolveTemplateURL(raw, base, streamName)
	if u == "" {
		return false
	}
	outputs[protocol] = &sharedpb.OutputEndpoint{Protocol: protocol, Url: u, Capabilities: BuildOutputCapabilities(protocol, isLive)}
	return true
}

func addWebSocketOutput(outputs map[string]*sharedpb.OutputEndpoint, rawOutputs map[string]any, protocol string, base string, streamName string, secureDefault bool, isLive bool, keys ...string) bool {
	raw, ok := findOutputRaw(rawOutputs, keys...)
	if !ok {
		return false
	}
	u := ResolveTemplateURL(raw, base, streamName)
	if u == "" {
		return false
	}
	wsURL := toWebSocketURL(u, secureDefault)
	if wsURL == "" {
		return false
	}
	outputs[protocol] = &sharedpb.OutputEndpoint{Protocol: protocol, Url: wsURL, Capabilities: BuildOutputCapabilities(protocol, isLive)}
	return true
}

func addDerivedOutput(outputs map[string]*sharedpb.OutputEndpoint, protocol string, base string, streamName string, isLive bool, path string) {
	if _, exists := outputs[protocol]; exists {
		return
	}
	outputs[protocol] = &sharedpb.OutputEndpoint{Protocol: protocol, Url: base + streamName + path, Capabilities: BuildOutputCapabilities(protocol, isLive)}
}

func addDerivedWebSocketOutput(outputs map[string]*sharedpb.OutputEndpoint, protocol string, base string, streamName string, secureDefault bool, isLive bool, path string) {
	if _, exists := outputs[protocol]; exists {
		return
	}
	wsBase := toWebSocketURL(base, secureDefault)
	if wsBase == "" {
		return
	}
	outputs[protocol] = &sharedpb.OutputEndpoint{Protocol: protocol, Url: wsBase + streamName + path, Capabilities: BuildOutputCapabilities(protocol, isLive)}
}

// BuildViewerEndpointFromOutputs selects the preferred browser-facing output
// from a node's raw Mist outputs. Raw Mist names are display labels
// ("HLS (TS)", "WebRTC with WebSocket signalling"); the returned Outputs map
// uses FrameWorks' canonical protocol keys ("HLS", "MIST_WEBRTC", ...).
func BuildViewerEndpointFromOutputs(nodeID string, nodeOutputs *NodeOutputs, streamName string, isLive bool) *sharedpb.ViewerEndpoint {
	if nodeOutputs == nil || nodeOutputs.Outputs == nil {
		return nil
	}
	baseURL := canonicalMistOutputBaseURL(nodeOutputs.BaseURL, nodeOutputs.Outputs, streamName)
	publicHost := ExtractPublicHostFromOutputs(nodeOutputs.Outputs)
	var protocol, endpointURL string
	if webrtcURL, ok := findOutputRaw(nodeOutputs.Outputs, "WebRTC", "WebRTC with WebSocket signalling"); ok {
		protocol = "webrtc"
		endpointURL = ResolveTemplateURLWithHost(webrtcURL, baseURL, streamName, publicHost)
	} else if hlsURL, ok := findOutputRaw(nodeOutputs.Outputs, "HLS", "HLS (TS)"); ok {
		protocol = "hls"
		endpointURL = ResolveTemplateURL(hlsURL, baseURL, streamName)
	}
	if endpointURL == "" {
		return nil
	}
	return &sharedpb.ViewerEndpoint{
		NodeId:   nodeID,
		BaseUrl:  baseURL,
		Protocol: protocol,
		Url:      endpointURL,
		Outputs:  BuildAdvertisedPlaybackOutputs(baseURL, nodeOutputs.Outputs, streamName, isLive),
	}
}

// BuildOutputsMap constructs the per-protocol outputs for a node/stream
func BuildOutputsMap(baseURL string, rawOutputs map[string]any, streamName string, isLive bool) map[string]*sharedpb.OutputEndpoint {
	outputs := make(map[string]*sharedpb.OutputEndpoint)

	base := canonicalMistOutputBaseURL(baseURL, rawOutputs, streamName)
	html := base + streamName + ".html"
	outputs["MIST_HTML"] = &sharedpb.OutputEndpoint{Protocol: "MIST_HTML", Url: html, Capabilities: BuildOutputCapabilities("MIST_HTML", isLive)}
	outputs["PLAYER_JS"] = &sharedpb.OutputEndpoint{Protocol: "PLAYER_JS", Url: base + "player.js", Capabilities: BuildOutputCapabilities("PLAYER_JS", isLive)}

	// Extract public host from HTTP outputs for HOST replacement in direct protocols
	publicHost := ExtractPublicHostFromOutputs(rawOutputs)

	// WHEP
	addResolvedOutput(outputs, rawOutputs, "WHEP", base, streamName, isLive, "WHEP", "WebRTC with WHEP signalling")
	if _, ok := outputs["WHEP"]; !ok {
		if u := DeriveWHEPFromHTML(html); u != "" {
			outputs["WHEP"] = &sharedpb.OutputEndpoint{Protocol: "WHEP", Url: u, Capabilities: BuildOutputCapabilities("WHEP", isLive)}
		}
	}

	if raw, ok := findOutputRaw(rawOutputs, "WebRTC", "WebRTC with WebSocket signalling"); ok {
		if u := ResolveTemplateURLWithHost(raw, base, streamName, publicHost); u != "" {
			outputs["MIST_WEBRTC"] = &sharedpb.OutputEndpoint{Protocol: "MIST_WEBRTC", Url: u, Capabilities: BuildOutputCapabilities("MIST_WEBRTC", isLive)}
		}
	}
	addResolvedOutput(outputs, rawOutputs, "HLS", base, streamName, isLive, "HLS", "HLS (TS)")
	addResolvedOutput(outputs, rawOutputs, "DASH", base, streamName, isLive, "DASH")
	addResolvedOutput(outputs, rawOutputs, "HLS_CMAF", base, streamName, isLive, "HLS (CMAF)", "CMAF")
	addResolvedOutput(outputs, rawOutputs, "MP4", base, streamName, isLive, "MP4", "MP4 progressive")
	addResolvedOutput(outputs, rawOutputs, "WEBM", base, streamName, isLive, "WEBM", "EBML", "MKV", "MKV progressive", "WebM progressive")
	addResolvedOutput(outputs, rawOutputs, "AAC", base, streamName, isLive, "AAC", "AAC progressive")
	addResolvedOutput(outputs, rawOutputs, "TS", base, streamName, isLive, "TS", "HTTPTS", "TS HTTP progressive")
	addResolvedOutput(outputs, rawOutputs, "H264", base, streamName, isLive, "H264", "Annex B progressive")
	if !isLive {
		addResolvedOutput(outputs, rawOutputs, "HTTP", base, streamName, isLive, "HTTP")
	}

	secureDefault := strings.HasPrefix(strings.ToLower(base), "https://")
	addWebSocketOutput(outputs, rawOutputs, "MEWS", base, streamName, secureDefault, isLive, "MP4 WebSocket", "MP4")
	addWebSocketOutput(outputs, rawOutputs, "MEWS_WEBM", base, streamName, secureDefault, isLive, "WebM WebSocket", "WEBM", "MKV", "MKV progressive")
	addWebSocketOutput(outputs, rawOutputs, "RAW_WS", base, streamName, secureDefault, isLive, "WSRaw", "WSRAW", "Raw WebSocket")
	addWebSocketOutput(outputs, rawOutputs, "H264_WS", base, streamName, secureDefault, isLive, "Annex B WebSocket", "H264")
	addWebSocketOutput(outputs, rawOutputs, "JSON_WS", base, streamName, secureDefault, isLive, "JSON WebSocket")

	if isLive {
		addDerivedWebSocketOutput(outputs, "RAW_WS", base, streamName, secureDefault, isLive, ".raw")
		addDerivedWebSocketOutput(outputs, "MEWS", base, streamName, secureDefault, isLive, ".mp4")
		addDerivedWebSocketOutput(outputs, "H264_WS", base, streamName, secureDefault, isLive, ".h264")
	}
	addDerivedOutput(outputs, "MP4", base, streamName, isLive, ".mp4")
	addDerivedOutput(outputs, "HLS", base, "hls/"+streamName, isLive, "/index.m3u8")

	directProtocols := []struct {
		protocol string
		keys     []string
	}{
		{protocol: "RTMP", keys: []string{"RTMP"}},
		{protocol: "RTSP", keys: []string{"RTSP"}},
		{protocol: "SRT", keys: []string{"SRT", "TSSRT"}},
		{protocol: "DTSC", keys: []string{"DTSC"}},
	}
	for _, direct := range directProtocols {
		raw, ok := findOutputRaw(rawOutputs, direct.keys...)
		if !ok {
			continue
		}
		if u := ResolveTemplateURLWithHost(raw, base, streamName, publicHost); u != "" {
			outputs[direct.protocol] = &sharedpb.OutputEndpoint{Protocol: direct.protocol, Url: u, Capabilities: BuildOutputCapabilities(direct.protocol, isLive)}
		}
	}

	return outputs
}

// BuildAdvertisedPlaybackOutputs resolves the selected node's complete public
// playback catalog from its fresh Mist output advertisement. It does not derive
// unreported listeners from a hostname; placement returns only capabilities the
// media server declared.
func BuildAdvertisedPlaybackOutputs(baseURL string, rawOutputs map[string]any, streamName string, isLive bool) map[string]*sharedpb.OutputEndpoint {
	protocols := []struct {
		name, mist string
	}{
		{"MIST_HTML", "mist_html"}, {"MIST_WEBRTC", "webrtc"}, {"WHEP", "whep"},
		{"HLS", "hls"}, {"DASH", "dash"}, {"HLS_CMAF", "cmaf"},
		{"MEWS", "wsmp4"}, {"MEWS_WEBM", "mews_webm"}, {"MP4", "mp4"}, {"WEBM", "webm"},
		{"TS", "ts"}, {"AAC", "aac"}, {"H264", "h264"}, {"H264_WS", "h264_ws"},
		{"RAW_WS", "raw_ws"}, {"JSON_WS", "json_ws"}, {"FLV", "flv"}, {"HDS", "hds"},
		{"SMOOTHSTREAMING", "smoothstreaming"}, {"SDP", "sdp"},
		{"RTMP", "rtmp"}, {"RTSP", "rtsp"}, {"SRT", "srt"}, {"DTSC", "dtsc"},
	}
	outputs := make(map[string]*sharedpb.OutputEndpoint, len(protocols))
	for _, protocol := range protocols {
		endpoint := mist.ResolvePlaybackURL(rawOutputs, baseURL, protocol.mist, streamName)
		if endpoint == "" {
			continue
		}
		outputs[protocol.name] = &sharedpb.OutputEndpoint{Protocol: protocol.name, Url: endpoint, Capabilities: BuildOutputCapabilities(protocol.name, isLive)}
	}
	if endpoint := mist.ResolveNativeMatroskaPlaybackURL(rawOutputs, baseURL, streamName); endpoint != "" {
		outputs["MKV"] = &sharedpb.OutputEndpoint{Protocol: "MKV", Url: endpoint, Capabilities: BuildOutputCapabilities("MKV", isLive)}
	}
	if html := outputs["MIST_HTML"]; html != nil {
		// player.js belongs to the observed HTTP listener, not a media format.
		if page, err := url.Parse(html.Url); err == nil {
			outputs["PLAYER_JS"] = &sharedpb.OutputEndpoint{
				Protocol: "PLAYER_JS", Url: page.ResolveReference(&url.URL{Path: "player.js"}).String(),
				Capabilities: BuildOutputCapabilities("PLAYER_JS", isLive),
			}
		}
	}
	return outputs
}

// BuildOutputCapabilities returns default capabilities for a given protocol and content type
func BuildOutputCapabilities(protocol string, isLive bool) *sharedpb.OutputCapability {
	caps := &sharedpb.OutputCapability{
		SupportsSeek:          !isLive,
		SupportsQualitySwitch: true,
		HasAudio:              true,
		HasVideo:              true,
	}
	switch strings.ToUpper(protocol) {
	case "WHEP":
		caps.SupportsQualitySwitch = false
		caps.SupportsSeek = false
	case "MP4", "WEBM", "MKV":
		caps.SupportsQualitySwitch = false
		caps.SupportsSeek = true
	case "AAC", "MP3", "FLAC", "WAV":
		caps.SupportsQualitySwitch = false
		caps.HasVideo = false
	case "H264":
		caps.SupportsQualitySwitch = false
		caps.HasAudio = false
	case "JSON", "JSON_WS":
		caps.SupportsSeek = false
		caps.SupportsQualitySwitch = false
		caps.HasAudio = false
		caps.HasVideo = false
	}
	return caps
}

// DeriveWHEPFromHTML derives a WHEP URL by replacing the trailing .../stream.html with .../webrtc/stream
func DeriveWHEPFromHTML(htmlURL string) string {
	u, err := url.Parse(htmlURL)
	if err != nil {
		return ""
	}
	path := strings.Trim(u.Path, "/")
	parts := strings.Split(path, "/")
	if len(parts) == 0 {
		return ""
	}
	last := parts[len(parts)-1]
	if !strings.HasSuffix(last, ".html") {
		return ""
	}
	stream := strings.TrimSuffix(last, ".html")
	base := parts[:len(parts)-1]
	base = append(base, "webrtc", stream)
	u.Path = "/" + strings.Join(base, "/")
	return u.String()
}

// CalculateGeoDistance calculates distance in km between two lat/lon points using Haversine formula
func CalculateGeoDistance(lat1, lon1, lat2, lon2 float64) float64 {
	const toRad = math.Pi / 180.0
	lat1Rad := lat1 * toRad
	lon1Rad := lon1 * toRad
	lat2Rad := lat2 * toRad
	lon2Rad := lon2 * toRad
	val := math.Sin(lat1Rad)*math.Sin(lat2Rad) + math.Cos(lat1Rad)*math.Cos(lat2Rad)*math.Cos(lon1Rad-lon2Rad)
	if val > 1 {
		val = 1
	}
	if val < -1 {
		val = -1
	}
	angle := math.Acos(val)
	return 6371.0 * angle
}

// DeriveMistHTTPBase returns the base URL another node reads a node's
// MistServer HTTP outputs at: the node's advertised public playback base
// (EDGE_PUBLIC_URL, https://<edge domain>/view), which the edge's Caddy
// routes to Mist over TLS. Mist's own HTTP listener is loopback-only. Returns
// "" when base is not an absolute http(s) URL.
func DeriveMistHTTPBase(base string) string {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
	return strings.TrimRight(u.String(), "/")
}

func isAuthorizedPeerCluster(clusterID string, peers []*clusterpeerpb.TenantClusterPeer) bool {
	if clusterID == "" {
		return false
	}
	if len(peers) == 0 {
		return false
	}
	for _, peer := range peers {
		if peer.GetClusterId() == clusterID {
			return true
		}
	}
	return false
}

// AuthoritativeClusterServable reports whether this Foghorn may serve an
// artifact whose authoritative bytes live on authoritativeCluster, given the
// tenant's freshly-resolved cluster-peer envelope. True when the bytes are
// served locally by this Foghorn and its cluster is allowed by the playback
// policy, or when the cluster is present in the current peer set. An empty
// legacy field resolves to this Foghorn's local cluster and is evaluated by the
// same policy; it is not an authorization bypass. Front doors (/play, ResolveViewerEndpoint,
// STREAM_SOURCE) gate on this before returning any viewer/relay URL, so a
// peer-allowlist change takes effect on the next resolve — no reconciliation
// and no per-block policy lookups.
func AuthoritativeClusterServable(authoritativeCluster, tenantID string, peers []*clusterpeerpb.TenantClusterPeer) bool {
	return authoritativeClusterServable(authoritativeCluster, tenantID, peers, true)
}

// AuthoritativeClusterServableWithPolicy is the signed-authority form. It
// keeps platform-shared playback opt-in while retaining the same official and
// explicit-peer rules.
func AuthoritativeClusterServableWithPolicy(authoritativeCluster, tenantID string, peers []*clusterpeerpb.TenantClusterPeer, allowPlatformShared bool) bool {
	return authoritativeClusterServable(authoritativeCluster, tenantID, peers, allowPlatformShared)
}

func authoritativeClusterServable(authoritativeCluster, tenantID string, peers []*clusterpeerpb.TenantClusterPeer, allowPlatformShared bool) bool {
	auth := strings.TrimSpace(authoritativeCluster)
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return false
	}
	if auth == "" {
		auth = strings.TrimSpace(GetLocalClusterID())
	}
	if isAuthorizedPeerCluster(auth, peers) {
		return true
	}
	if auth == GetLocalClusterID() || isServedCluster(auth) {
		if IsPlatformSharedCluster(auth) && !allowPlatformShared {
			return false
		}
		return ClusterServeAccessibleForTenantEnvelopeWithPolicy(auth, tenantID, "", peers, allowPlatformShared)
	}
	return false
}

// PlaybackEdgeRedirectURL builds a viewer /play redirect to an edge from the
// edge's advertised BaseUrl. BaseUrl is the playback base — it may be a bare
// host ("edge.example") or a full URL with a path ("https://edge.example/view").
// Both the host and any path/scheme are normalized to "https://<host>/play/<id>",
// avoiding the "https://https://edge/view/play/..." malformations from naive
// "https://" + BaseUrl concatenation.
func PlaybackEdgeRedirectURL(baseURL, playbackID string) string {
	b := strings.TrimSpace(baseURL)
	if i := strings.Index(b, "://"); i >= 0 {
		b = b[i+3:]
	}
	if i := strings.IndexByte(b, '/'); i >= 0 {
		b = b[:i]
	}
	if b == "" {
		return ""
	}
	return "https://" + b + "/play/" + playbackID
}

// resolveRemoteArtifact handles cross-cluster artifact resolution by
// calling PrepareArtifact on the origin cluster's Foghorn. The peer
// validates the artifact, adopts the row locally (so future
// permissions/lifecycle checks see it), and returns a viewer endpoint
// pointing at a local edge. Bytes are read on demand by the relay's
// federation path — RelayResolve federates back to the origin cluster
// and reads block-by-block from either the origin's presigned S3 URL
// (synced) or the origin node's Helmsman directly via an opaque
// peer-relay grant the origin Foghorn authorizes online
// (hot-but-unsynced). No local copy is created.
func resolveRemoteArtifact(ctx context.Context, deps *PlaybackDependencies, playbackID, artifactHash, originClusterID, contentType, tenantID string, clusterPeers []*clusterpeerpb.TenantClusterPeer, artifactResp *commodorepb.ResolveArtifactPlaybackIDResponse) (*sharedpb.ViewerEndpointResponse, error) {
	return resolveRemoteArtifactWithMetadata(ctx, deps, playbackID, artifactHash, originClusterID, contentType, tenantID, clusterPeers, artifactResp, true)
}

func resolveRemoteArtifactWithMetadata(ctx context.Context, deps *PlaybackDependencies, playbackID, artifactHash, originClusterID, contentType, tenantID string, clusterPeers []*clusterpeerpb.TenantClusterPeer, artifactResp *commodorepb.ResolveArtifactPlaybackIDResponse, allowConnectedMetadata bool) (*sharedpb.ViewerEndpointResponse, error) {
	if strings.EqualFold(contentType, "dvr") {
		return nil, fmt.Errorf("DVR archive playback requires a bounded chapter request; use dvrChapter for cross-cluster DVR replay")
	}
	if deps.PeerResolver == nil {
		return nil, fmt.Errorf("peer resolver not available for cross-cluster artifact")
	}
	// clusterPeers is the reachability-filtered routing set; the authority set
	// is the tenant's stable grants. An origin missing only from the former is
	// an outage to retry, not a permission refusal.
	if !isAuthorizedPeerCluster(originClusterID, clusterPeers) {
		if isAuthorizedPeerCluster(originClusterID, artifactResp.GetAuthorityClusterPeers()) {
			return nil, fmt.Errorf("%w: origin cluster %s is entitled but not reachable from %s (routing peers %v)",
				ErrOriginClusterUnreachable, originClusterID, deps.LocalClusterID, peerClusterIDs(clusterPeers))
		}
		return nil, grpcstatus.Errorf(codes.PermissionDenied, "origin cluster %s is not authorized for tenant", originClusterID)
	}
	addr := deps.PeerResolver.GetPeerAddr(originClusterID)
	if addr == "" {
		return nil, fmt.Errorf("%w: origin cluster %s has no known federation address", ErrOriginClusterUnreachable, originClusterID)
	}

	fedLog := controlLogger().WithFields(logging.Fields{
		"playback_id": playbackID, "artifact_hash": artifactHash, "tenant_id": tenantID, "content_type": contentType,
		"origin_cluster_id": originClusterID, "origin_addr": addr, "local_cluster_id": deps.LocalClusterID,
	})
	resp, err := deps.FedClient.PrepareArtifact(ctx, originClusterID, addr, &foghornfederationpb.PrepareArtifactRequest{
		ArtifactId:        artifactHash,
		RequestingCluster: deps.LocalClusterID,
		ArtifactType:      contentType,
		TenantId:          tenantID,
	})
	if err != nil {
		fedLog.WithError(err).Warn("Cross-cell PrepareArtifact call failed")
		return nil, fmt.Errorf("failed to prepare artifact from origin cluster: %w", err)
	}
	fedLog.WithFields(logging.Fields{
		"ready": resp.GetReady(), "refusal": resp.GetError(), "redirect_cluster_id": resp.GetRedirectClusterId(),
		"presigned": resp.GetUrl() != "", "peer_relay": resp.GetPeerRelayUrl() != "",
	}).Info("Cross-cell PrepareArtifact answered")

	// Single-hop redirect: when the origin cluster reports the bytes live on
	// a different storage cluster, re-issue PrepareArtifact against that
	// cluster. Chained redirects fail closed — a redirected response that
	// itself carries redirect_cluster_id is rejected to avoid loops.
	// origin_cluster_id stays as the artifact's authoritative producer;
	// storage_cluster_id captures where the bytes actually live.
	storageClusterID := ""
	if redirect := strings.TrimSpace(resp.GetRedirectClusterId()); redirect != "" {
		if redirect == originClusterID || redirect == deps.LocalClusterID {
			return nil, fmt.Errorf("storage redirect loop: origin %s -> %s", originClusterID, redirect)
		}
		if !isAuthorizedPeerCluster(redirect, clusterPeers) {
			return nil, fmt.Errorf("storage redirect cluster %s is not authorized for tenant", redirect)
		}
		redirectAddr := deps.PeerResolver.GetPeerAddr(redirect)
		if redirectAddr == "" {
			return nil, fmt.Errorf("storage redirect cluster %s address unknown", redirect)
		}
		resp, err = deps.FedClient.PrepareArtifact(ctx, redirect, redirectAddr, &foghornfederationpb.PrepareArtifactRequest{
			ArtifactId:        artifactHash,
			RequestingCluster: deps.LocalClusterID,
			ArtifactType:      contentType,
			TenantId:          tenantID,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to prepare artifact from storage cluster %s: %w", redirect, err)
		}
		if chained := strings.TrimSpace(resp.GetRedirectClusterId()); chained != "" {
			return nil, fmt.Errorf("chained storage redirect rejected: %s -> %s -> %s", originClusterID, redirect, chained)
		}
		storageClusterID = redirect
	}

	if resp.GetError() == PrepareArtifactNotFoundRefusal {
		return nil, fmt.Errorf("origin cluster %s: %w", originClusterID, ErrPlaybackContentNotFound)
	}
	if resp.GetError() == PrepareArtifactFailedRefusal {
		return nil, fmt.Errorf("origin cluster %s: %w", originClusterID, ErrPlaybackContentFailed)
	}
	if resp.GetError() == PrepareArtifactNotReadyRefusal {
		return nil, fmt.Errorf("origin cluster %s: %w", originClusterID, ErrPlaybackContentNotReady)
	}
	if resp.GetError() != "" {
		return nil, fmt.Errorf("origin cluster error: %s", resp.GetError())
	}
	if !resp.GetReady() {
		// Fail-fast: same semantics as the STREAM_SOURCE cross-cluster
		// path (cross_cluster_artifact.go). The origin has neither a durable
		// S3 copy nor a servable hot peer-relay node yet; caller surfaces an
		// error and retries at the application layer rather than us hiding the
		// retry behind a 202 polling loop.
		return nil, fmt.Errorf("remote artifact not yet available at origin: %w", ErrCrossClusterArtifactUnavailable)
	}

	// Adopt the artifact locally as a cross-cluster pointer via the shared
	// helper (same row shape STREAM_SOURCE writes — one adoption path,
	// RelayResolve reads the row). The row MUST be written: the recursion
	// below routes on it, and a missing/non-s3 row re-enters
	// resolveRemoteArtifact and loops. So a failed upsert fails closed here
	// rather than recursing without the row. origin_cluster_id stays the
	// producer; storage_cluster_id captures any storage redirect.
	if adoptErr := adoptRemoteArtifactRow(ctx, deps.DB, artifactHash, contentType, tenantID, resp.GetInternalName(), resp.GetStreamInternalName(), resp.GetFormat(), originClusterID, storageClusterID, resp.GetUrl() != ""); adoptErr != nil {
		return nil, fmt.Errorf("%w: %w", ErrCrossClusterArtifactUnavailable, adoptErr)
	}

	// Row adopted; recurse into the local resolution path. The recursed
	// call's DB query will find the adopted row and route playback through
	// a local storage edge whose Helmsman relay reads peer S3 on demand
	// via RelayResolve federation. No local byte copy is created.
	return resolveArtifactPlaybackWithResp(ctx, deps, playbackID, artifactResp, allowConnectedMetadata)
}

// isRemoteOriginCluster reports whether an artifact's origin cluster belongs to
// another cell. A Foghorn serves several media clusters of its cell, so an
// origin other than its own CLUSTER_ID can still be local; such an artifact is
// never prepared or adopted through federation.
func isRemoteOriginCluster(originClusterID string, deps *PlaybackDependencies) bool {
	return originClusterID != "" && originClusterID != deps.LocalClusterID && !isServedCluster(originClusterID)
}

// localOriginRelayable reports whether a local, not yet synced artifact can be
// served through the relay: its origin is this cell and a complete origin copy
// was seen recently. The in-memory inventory of this replica can lag the node's
// holder replica by up to one artifact report, so the relay, which reads the
// durable origin row with its own completeness and freshness gates, carries the
// viewer instead of failing.
func localOriginRelayable(ctx context.Context, deps *PlaybackDependencies, artifactHash, originClusterID string) bool {
	if deps.DB == nil || isRemoteOriginCluster(originClusterID, deps) {
		return false
	}
	_, err := foghorndb.New(deps.DB).GetFreshRelayOriginNode(ctx, foghorndb.GetFreshRelayOriginNodeParams{ArtifactHash: artifactHash})
	return err == nil
}

// The primary reserves the playback; a fallback reserves only if the player connects to it.
func reserveArtifactPlaybackResponse(ctx context.Context, response *sharedpb.ViewerEndpointResponse, stream string) (*sharedpb.ViewerEndpointResponse, error) {
	if mist.ViewerSessionID(response.GetPrimary().GetUrl()) != "" {
		return response, nil
	}
	id, err := mist.NewViewerSessionID()
	if err != nil {
		return nil, fmt.Errorf("issue artifact viewer session: %w", err)
	}
	endpoints := append([]*sharedpb.ViewerEndpoint{response.Primary}, response.Fallbacks...)
	for i, endpoint := range endpoints {
		allowed, err := state.DefaultManager().PrepareViewerBandwidth(ctx, id, endpoint.GetNodeId(), stream)
		if err != nil {
			return nil, err
		}
		if !allowed {
			continue
		}
		copy(endpoints[1:i+1], endpoints[:i])
		endpoints[0] = endpoint
		response.Primary, response.Fallbacks = endpoints[0], endpoints[1:]
		AppendViewerSession(response, id)
		return response, nil
	}
	return nil, fmt.Errorf("%w: node egress capacity exhausted", ErrStoredMediaPlacementUnavailable)
}
