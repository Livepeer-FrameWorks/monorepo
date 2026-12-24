package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"frameworks/api_balancing/internal/state"

	"golang.org/x/sync/singleflight"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
)

// liveResolveGroup collapses concurrent direct ResolvePlaybackID fallbacks for
// the same playback_id into a single Commodore RPC.
var liveResolveGroup singleflight.Group

// CommodoreClient holds the reference to the commodore gRPC client for resolution.
// This should be set during application initialization (e.g. in handlers.Init).
var CommodoreClient *commodore.GRPCClient

// SetCommodoreClient updates the Commodore client reference for resolution.
func SetCommodoreClient(client *commodore.GRPCClient) {
	CommodoreClient = client
}

// StreamTarget describes the resolution result.
type StreamTarget struct {
	InternalName    string
	StreamID        string
	OriginClusterID string
	// FixedNode is set if the stream is pinned to a specific node (e.g. VOD artifact).
	// If empty, the stream is dynamic/live and can be served by any capable edge.
	FixedNode string
	// FixedNodeID is the node ID corresponding to FixedNode
	FixedNodeID string
	IsVod       bool
	// TenantID associated with the stream/artifact.
	TenantID string
	// ContentType indicates the artifact type: "clip", "dvr", or "live"
	ContentType                 string
	ClusterPeers                []*clusterpeerpb.TenantClusterPeer // Tenant's cluster context from Commodore
	AuthorityClusterPeers       []*clusterpeerpb.TenantClusterPeer // Stable tenant grants used for local-authority comparison
	OfficialClusterID           string
	AllowPlatformSharedPlayback bool
	LocalAuthority              bool
	RequiresAuth                bool
	RequiresAuthKnown           bool
}

// ResolveStream determines the target stream name and node constraint for a given input.
// Input can be: Internal Name, View Key, or Artifact Playback ID.
// This unifies resolution logic across HTTP handlers and Mist triggers.
func ResolveStream(ctx context.Context, input string) (*StreamTarget, error) {
	// 1. Already canonical internal name (live+ / vod+)
	// Use mist.ExtractInternalName for generic prefix stripping
	if strings.HasPrefix(input, "live+") {
		target := &StreamTarget{InternalName: input}
		if CommodoreClient != nil {
			internal := mist.ExtractInternalName(input)
			if internal != "" {
				resp, err := CommodoreClient.ResolveInternalName(ctx, internal)
				if err != nil {
					return &StreamTarget{}, fmt.Errorf("resolve live stream authority: %w", err)
				}
				if resp.GetTenantId() == "" {
					return &StreamTarget{}, fmt.Errorf("resolve live stream authority: missing tenant identity")
				}
				target.TenantID = resp.TenantId
				target.StreamID = resp.StreamId
				target.OriginClusterID = resp.GetOriginClusterId()
				target.ContentType = "live"
				target.ClusterPeers = resp.ClusterPeers
				target.RequiresAuth = resp.GetRequiresAuth()
				target.RequiresAuthKnown = true
			}
		}
		return target, nil
	}

	if strings.HasPrefix(input, "vod+") {
		artifactInternal := mist.ExtractInternalName(input)
		target := &StreamTarget{InternalName: input, IsVod: true}
		if CommodoreClient != nil && artifactInternal != "" {
			resp, err := CommodoreClient.ResolveArtifactInternalName(ctx, artifactInternal)
			if err != nil {
				return &StreamTarget{}, fmt.Errorf("resolve VOD stream authority: %w", err)
			}
			if !resp.Found || resp.GetTenantId() == "" {
				return &StreamTarget{}, fmt.Errorf("resolve VOD stream authority: artifact or tenant identity not found")
			}
			target.TenantID = resp.TenantId
			target.StreamID = resp.StreamId
			target.OriginClusterID = resp.GetOriginClusterId()
			target.ContentType = resp.ContentType
			target.ClusterPeers = resp.ClusterPeers
			target.RequiresAuth = resp.GetRequiresAuth()
			target.RequiresAuthKnown = true
			applyArtifactPlacement(ctx, resp.ArtifactHash, target)
		}
		return target, nil
	}

	// Canonical "dvr+<dvr_internal_name>" — the rolling-DVR playback
	// surface of an actively recording stream. Chapter playback flows
	// through the chapter artifact's public playback_id (resolved by
	// the artifact-playback path below); a dvr+ token whose body is
	// NOT a DVR artifact internal name is treated as not-found so the
	// legacy dvr+<chapter_id> shape does not silently masquerade as a
	// DVR target.
	if strings.HasPrefix(input, "dvr+") {
		token := strings.TrimPrefix(input, "dvr+")
		if CommodoreClient != nil && token != "" {
			if resp, err := CommodoreClient.ResolveArtifactInternalName(ctx, token); err == nil && resp.Found && resp.GetContentType() == "dvr" {
				target := &StreamTarget{
					InternalName: input,
					ContentType:  "dvr",
					// Live-type transport (local manifest on origin, DTSC
					// pull cross-node), not relay/S3 — IsVod stays false.
					IsVod:             false,
					TenantID:          resp.TenantId,
					StreamID:          resp.StreamId,
					OriginClusterID:   resp.GetOriginClusterId(),
					ClusterPeers:      resp.ClusterPeers,
					RequiresAuth:      resp.GetRequiresAuth(),
					RequiresAuthKnown: true,
				}
				applyArtifactPlacement(ctx, resp.ArtifactHash, target)
				return target, nil
			}
		}
		// Sentinel empty target + error: callers branch on InternalName=="" to
		// mean "not found" without nil-checking the target pointer.
		return &StreamTarget{}, fmt.Errorf("dvr+ token does not resolve to a DVR artifact internal name")
	}

	// 2a. Chapter playback ID (Commodore-minted public ID for a chapter
	// VOD artifact). Resolve this before the generic VOD registry path
	// because chapter artifacts inherit auth + stream context from the
	// parent DVR, not from a standalone VOD policy row.
	if resp, ok := resolveChapterArtifactPlaybackResp(ctx, input); ok {
		target := &StreamTarget{
			InternalName:      "vod+" + resp.InternalName,
			IsVod:             true,
			TenantID:          resp.TenantId,
			StreamID:          resp.StreamId,
			OriginClusterID:   resp.GetOriginClusterId(),
			ContentType:       resp.ContentType,
			ClusterPeers:      resp.ClusterPeers,
			RequiresAuth:      resp.GetRequiresAuth(),
			RequiresAuthKnown: true,
		}
		applyArtifactPlacement(ctx, resp.ArtifactHash, target)
		return target, nil
	}

	// 2b. Artifact playback ID (clip / dvr / vod). DVR rewrites to
	// dvr+<dvr_internal_name> — its own Mist stream identity, distinct
	// from vod+. Active DVR is served from the recording origin's
	// rolling artefacts (local manifest on origin, DTSC pull on other
	// edges); finalized DVR resolves to the latest playable chapter
	// via the relay → S3 path. Clips and VODs share vod+<internal_name>.
	if CommodoreClient != nil {
		if resp, err := CommodoreClient.ResolveArtifactPlaybackID(ctx, input); err == nil && resp.Found {
			prefix := "vod+"
			isVod := true
			if resp.GetContentType() == "dvr" {
				prefix = "dvr+"
				isVod = false
			}
			target := &StreamTarget{
				InternalName:      prefix + resp.InternalName,
				IsVod:             isVod,
				TenantID:          resp.TenantId,
				StreamID:          resp.StreamId,
				OriginClusterID:   resp.GetOriginClusterId(),
				ContentType:       resp.ContentType,
				ClusterPeers:      resp.ClusterPeers,
				RequiresAuth:      resp.GetRequiresAuth(),
				RequiresAuthKnown: true,
			}
			applyArtifactPlacement(ctx, resp.ArtifactHash, target)
			return target, nil
		}

		if isArtifactHashCandidate(input) {
			if target := resolveArtifactHashStreamTarget(ctx, input); target != nil {
				return target, nil
			}
		}
	}

	// An artifact lookup the control plane left unanswered can spend the whole
	// request. A target found after that is of no use, since placement and
	// policy have no time left to decide on it, so the caller learns that the
	// control plane did not answer.
	if err := ctx.Err(); err != nil {
		return &StreamTarget{}, fmt.Errorf("resolve playback id: %w", err)
	}

	// 3. Live view keys (playback_id) — internal name shape is ingest-mode aware.
	// push streams      → live+<internal>      (wildcard adapter; resolved at PUSH_REWRITE)
	// pull streams      → pull+<internal>      (wildcard adapter; STREAM_SOURCE resolves upstream)
	// mist_native       → <internal> (bare)    (concrete Mist config; literal source set by sidecar Apply)
	// Bare names are reserved for concrete configs; new ingest modes must
	// not introduce a fourth `<word>+` prefix without explicit design review.
	//
	// The registry is the primary resolver: it singleflights concurrent
	// lookups for one playback_id into a single Commodore RPC and serves a
	// stale-but-known entry when Commodore/DB is transiently unreachable, so a
	// viewer burst doesn't stampede the control plane and a known-live stream
	// keeps resolving through a blip. RuntimeName encodes the live+/pull+/bare
	// shape; the entry carries the auth + cluster-peer fields hydrated from
	// ResolveStreamContext.
	if StreamRegistryInstance != nil {
		entry, err := StreamRegistryInstance.ResolveSourceByPlaybackID(ctx, input)
		switch {
		case err == nil && entry.RuntimeName != "":
			return &StreamTarget{
				InternalName:      entry.RuntimeName,
				IsVod:             false,
				TenantID:          entry.TenantID,
				StreamID:          entry.StreamID,
				OriginClusterID:   entry.OriginClusterID,
				ContentType:       "live",
				ClusterPeers:      entry.ClusterPeers,
				RequiresAuth:      entry.RequiresAuth,
				RequiresAuthKnown: entry.RequiresAuthKnown,
			}, nil
		case errors.Is(err, ErrUnknownStream):
			// Authoritative not-found (incl. admission-rejected): never serve
			// stale over it and never resurrect via the direct path.
			return &StreamTarget{}, nil
		}
		// Transient registry error with no usable cached entry falls through to
		// the direct path. The registry hydrates via ResolveStreamContext,
		// which also depends on Quartermaster + Purser; ResolvePlaybackID needs
		// only Commodore, so a QM/Purser blip must not block a cold resolve the
		// direct path can still answer.
	}

	// Registry not wired (unit tests / early boot) or transient fallthrough.
	// Singleflight here too so concurrent cold callers collapse to one
	// Commodore RPC. ResolveStream has no per-caller state, so the shared
	// *StreamTarget is safe to return to every waiter (callers read, never
	// mutate it).
	if CommodoreClient != nil {
		v, err := awaitShared(ctx, liveResolveGroup.DoChan(input, func() (any, error) {
			// Detach the shared RPC from the winning caller's cancellation (and
			// bound it) so an abandoned caller can't fail the round for every
			// waiter — same isolation the registry hydrate uses.
			rpcCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			resp, err := CommodoreClient.ResolvePlaybackID(rpcCtx, input)
			if err != nil {
				return nil, err
			}
			var internalName string
			switch resp.GetIngestMode() {
			case "pull":
				internalName = "pull+" + resp.InternalName
			case "mist_native":
				internalName = resp.InternalName
			default:
				internalName = "live+" + resp.InternalName
			}
			return &StreamTarget{
				InternalName:      internalName,
				IsVod:             false,
				TenantID:          resp.TenantId,
				StreamID:          resp.StreamId,
				OriginClusterID:   resp.GetOriginClusterId(),
				ContentType:       "live",
				ClusterPeers:      resp.ClusterPeers,
				RequiresAuth:      resp.GetRequiresAuth(),
				RequiresAuthKnown: true,
			}, nil
		}))
		if err == nil {
			if target, ok := v.(*StreamTarget); ok {
				return target, nil
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return &StreamTarget{}, fmt.Errorf("resolve playback id: %w", err)
	}

	// 4. Nothing matched — stream does not exist.
	return &StreamTarget{}, nil
}

func resolveArtifactHashStreamTarget(ctx context.Context, artifactHash string) *StreamTarget {
	if CommodoreClient == nil || artifactHash == "" {
		return nil
	}

	if resp, err := CommodoreClient.ResolveDVRHash(ctx, artifactHash); err == nil && resp.GetFound() {
		requiresAuth, requiresKnown, clusterPeers := resolveArtifactPolicy(ctx, resp.GetInternalName())
		target := &StreamTarget{
			InternalName:      "dvr+" + resp.GetInternalName(),
			IsVod:             false,
			TenantID:          resp.GetTenantId(),
			StreamID:          resp.GetStreamId(),
			OriginClusterID:   resp.GetOriginClusterId(),
			ContentType:       "dvr",
			ClusterPeers:      clusterPeers,
			RequiresAuth:      requiresAuth,
			RequiresAuthKnown: requiresKnown,
		}
		applyArtifactPlacement(ctx, artifactHash, target)
		return target
	}

	if resp, err := CommodoreClient.ResolveClipHash(ctx, artifactHash); err == nil && resp.GetFound() {
		requiresAuth, requiresKnown, clusterPeers := resolveArtifactPolicy(ctx, resp.GetInternalName())
		target := &StreamTarget{
			InternalName:      "vod+" + resp.GetInternalName(),
			IsVod:             true,
			TenantID:          resp.GetTenantId(),
			StreamID:          resp.GetStreamId(),
			OriginClusterID:   resp.GetOriginClusterId(),
			ContentType:       "clip",
			ClusterPeers:      clusterPeers,
			RequiresAuth:      requiresAuth,
			RequiresAuthKnown: requiresKnown,
		}
		applyArtifactPlacement(ctx, artifactHash, target)
		return target
	}

	if resp, err := CommodoreClient.ResolveVodHash(ctx, artifactHash); err == nil && resp.GetFound() {
		requiresAuth, requiresKnown, clusterPeers := resolveArtifactPolicy(ctx, resp.GetInternalName())
		contentType := canonicalResolvedVODContentType(resp.GetContentType())
		target := &StreamTarget{
			InternalName:      "vod+" + resp.GetInternalName(),
			IsVod:             true,
			TenantID:          resp.GetTenantId(),
			OriginClusterID:   resp.GetOriginClusterId(),
			ContentType:       contentType,
			ClusterPeers:      clusterPeers,
			RequiresAuth:      requiresAuth,
			RequiresAuthKnown: requiresKnown,
		}
		applyArtifactPlacement(ctx, artifactHash, target)
		return target
	}

	return nil
}

func resolveArtifactPolicy(ctx context.Context, artifactInternalName string) (bool, bool, []*clusterpeerpb.TenantClusterPeer) {
	if CommodoreClient == nil || artifactInternalName == "" {
		return false, false, nil
	}
	resp, err := CommodoreClient.ResolveArtifactInternalName(ctx, artifactInternalName)
	if err != nil || resp == nil || !resp.GetFound() {
		return false, false, nil
	}
	return resp.GetRequiresAuth(), true, resp.GetClusterPeers()
}

// ResolveArtifactByHash resolves an artifact hash to tenant/content context and placement.
// Intended for internal use only (no legacy playback support).
func ResolveArtifactByHash(ctx context.Context, artifactHash string) (*StreamTarget, error) {
	if artifactHash == "" {
		return &StreamTarget{}, nil
	}

	target := &StreamTarget{
		IsVod: true,
	}

	// Resolve TenantID and ContentType via Commodore (business registry owner) BEFORE placement: applyArtifactPlacement
	// entitlement-filters candidate holders by target.TenantID, so the tenant must be resolved first or the filter would
	// fail closed and leave FixedNode unset. First resolver match wins.
	if CommodoreClient != nil {
		if resp, err := CommodoreClient.ResolveClipHash(ctx, artifactHash); err == nil && resp.Found {
			target.TenantID = resp.TenantId
			target.StreamID = resp.StreamId
			target.OriginClusterID = resp.GetOriginClusterId()
			target.ContentType = "clip"
			if resp.InternalName != "" {
				target.InternalName = "vod+" + resp.InternalName
			}
		} else if resp, err := CommodoreClient.ResolveDVRHash(ctx, artifactHash); err == nil && resp.Found {
			target.TenantID = resp.TenantId
			target.StreamID = resp.StreamId
			target.OriginClusterID = resp.GetOriginClusterId()
			target.ContentType = "dvr"
			if resp.InternalName != "" {
				target.InternalName = "vod+" + resp.InternalName
			}
		} else if resp, err := CommodoreClient.ResolveVodHash(ctx, artifactHash); err == nil && resp.Found {
			target.TenantID = resp.TenantId
			target.OriginClusterID = resp.GetOriginClusterId()
			target.ContentType = canonicalResolvedVODContentType(resp.GetContentType())
			if resp.InternalName != "" {
				target.InternalName = "vod+" + resp.InternalName
			}
		}
	}

	applyArtifactPlacement(ctx, artifactHash, target)
	return target, nil
}

func canonicalResolvedVODContentType(contentType string) string {
	if strings.EqualFold(strings.TrimSpace(contentType), "chapter") {
		return "chapter"
	}
	return "vod"
}

// EntitledArtifactHost returns the best node that reports the artifact and
// whose cluster may serve its tenant. Any node can report any artifact, so a
// holder is pinned for playback only through this check.
func EntitledArtifactHost(artifactHash, tenantID string) (host, nodeID string) {
	manager := state.DefaultManager()
	if manager == nil || artifactHash == "" || tenantID == "" {
		return "", ""
	}
	bestScore := int64(0)
	for _, n := range manager.FindNodesByArtifactHash(artifactHash) {
		if n.Host == "" || (host != "" && n.Score <= bestScore) || !ClusterServeAccessibleForTenant(n.ClusterID, tenantID) {
			continue
		}
		host, nodeID, bestScore = n.Host, n.NodeID, n.Score
	}
	return host, nodeID
}

func applyArtifactPlacement(ctx context.Context, artifactHash string, target *StreamTarget) {
	if target == nil || artifactHash == "" {
		return
	}

	// SECURITY: FixedNode BYPASSES the tenant-scoped balancer — handleStreamBalancing returns it verbatim, skipping the
	// KeyClusterScope gate. So every candidate MUST be entitlement-filtered here against target.TenantID, or a node in a
	// cluster not entitled to this tenant (e.g. a third-party edge advertising storage, or holding an artifact copy)
	// could capture and blackhole/redirect the tenant's playback routing. Capability/holdership stay scheduler input;
	// ClusterServeAccessibleForTenant is the serve-scoped authorization gate because this path selects only playback
	// readers, never processing or durable writers. An empty/unresolved tenant fails the predicate closed, so no
	// FixedNode is set and the request falls through to the normal balancer.
	tenantID := target.TenantID

	if host, nodeID := EntitledArtifactHost(artifactHash, tenantID); host != "" {
		target.FixedNode = host
		target.FixedNodeID = nodeID
		return
	}

	// Cache miss: no ENTITLED local node holds the artifact. Pick any storage-capable edge IN AN ENTITLED CLUSTER —
	// Helmsman's read-through relay fetches from S3 on demand the first time a viewer requests it. No bulk-copy step.
	if artifactRepo != nil {
		if info, err := artifactRepo.GetArtifactSyncInfo(ctx, artifactHash); err == nil && info != nil && info.SyncStatus == "synced" && info.S3URL != "" {
			if target.ContentType == "" {
				target.ContentType = info.ArtifactType
			}
			if loadBalancerInstance != nil {
				for _, node := range loadBalancerInstance.GetNodes() {
					if node.CapStorage && node.IsHealthy && ClusterServeAccessibleForTenant(node.ClusterID, tenantID) {
						target.FixedNodeID = node.NodeID
						if baseURL, err := loadBalancerInstance.GetNodeByID(node.NodeID); err == nil {
							target.FixedNode = baseURL
						}
						break
					}
				}
			}
		}
	}
}
