package triggers

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"frameworks/api_balancing/internal/control"
	localauthority "frameworks/api_balancing/internal/mediaauthority"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// errNoPlaybackGrant: this cell holds no ready signed authority the grant
// could be drawn from, so the edge keeps asking Foghorn per request.
var errNoPlaybackGrant = errors.New("no ready signed media authority for this stream in this cell")

// playbackGrantPushTimeout bounds the grant pushes one authority apply starts.
const playbackGrantPushTimeout = 10 * time.Second

// PlaybackGrantDelivery reaches the edges holding grants. The default is the
// control package's connection-scoped delivery.
type PlaybackGrantDelivery interface {
	// Offer reports whether the grant was sent; an edge already holding an
	// equivalent grant is not sent it again.
	Offer(nodeID string, grant *ipcpb.PlaybackGrant) (bool, error)
	Holders(internalName string) []string
	// HeldStreams returns the Mist names of granted streams with the bare
	// internal name, or of the tenant when internalName is empty.
	HeldStreams(internalName, tenantID string) []string
}

type controlPlaybackGrantDelivery struct{}

func (controlPlaybackGrantDelivery) Offer(nodeID string, grant *ipcpb.PlaybackGrant) (bool, error) {
	return control.OfferPlaybackGrant(nodeID, grant)
}

func (controlPlaybackGrantDelivery) Holders(internalName string) []string {
	return control.PlaybackGrantHolders(internalName)
}

func (controlPlaybackGrantDelivery) HeldStreams(internalName, tenantID string) []string {
	return control.PlaybackGrantStreams(internalName, tenantID)
}

// SetPlaybackGrantDelivery replaces how grants reach edges.
func (p *Processor) SetPlaybackGrantDelivery(delivery PlaybackGrantDelivery) {
	p.playbackGrants = delivery
}

func (p *Processor) playbackGrantDelivery() PlaybackGrantDelivery {
	if p.playbackGrants != nil {
		return p.playbackGrants
	}
	return controlPlaybackGrantDelivery{}
}

// playbackGrantFromLocal composes an edge grant from the ready object and
// tenant authority a playback decision was just made on. Its validity is the
// authority's own hard validity, so the edge never answers past the point
// where this cell would stop answering from the same authority.
func playbackGrantFromLocal(local localPlaybackAuthority, requested string) *ipcpb.PlaybackGrant {
	object := local.object.Authority
	grant := &ipcpb.PlaybackGrant{
		InternalName:           local.target.InternalName,
		TenantId:               object.GetTenantId(),
		Policy:                 playbackGrantPolicy(object.GetPlaybackPolicy()),
		ObjectAuthorityVersion: local.object.Version,
		TenantAuthorityVersion: local.tenant.Version,
	}
	validUntil := local.object.ValidUntil
	if !local.tenant.ValidUntil.IsZero() && local.tenant.ValidUntil.Before(validUntil) {
		validUntil = local.tenant.ValidUntil
	}
	grant.ValidUntil = timestamppb.New(validUntil)
	for _, name := range []string{object.GetPlaybackId(), requested} {
		name = strings.TrimSpace(name)
		if name != "" && name != grant.InternalName && !slices.Contains(grant.RequestedNames, name) {
			grant.RequestedNames = append(grant.RequestedNames, name)
		}
	}
	slices.Sort(grant.RequestedNames)
	return grant
}

// playbackGrantPolicy carries the edge-checkable part of a playback policy.
// A webhook policy's secret never leaves the cell: the edge sends every new
// session of such a stream to Foghorn, as it does for an authority that
// requires connected evaluation or a kind it does not know.
func playbackGrantPolicy(policy *mediaauthoritypb.PlaybackPolicy) *ipcpb.PlaybackGrantPolicy {
	out := &ipcpb.PlaybackGrantPolicy{
		Kind:           ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_CONNECTED,
		AllowedOrigins: slices.Clone(policy.GetAllowedOrigins()),
	}
	if policy.GetConnectedOnly() {
		return out
	}
	switch policy.GetKind() {
	case mediaauthoritypb.PlaybackPolicyKind_PLAYBACK_POLICY_KIND_PUBLIC:
		out.Kind = ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC
	case mediaauthoritypb.PlaybackPolicyKind_PLAYBACK_POLICY_KIND_JWT:
		jwt := policy.GetJwt()
		out.Kind = ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_JWT
		out.AllowedKids = slices.Clone(jwt.GetAllowedKeyIds())
		out.RequiredAudiences = slices.Clone(jwt.GetRequiredAudiences())
		out.RequiredClaimsJson = cloneLocalClaims(jwt.GetRequiredClaimsJson())
		for _, key := range jwt.GetActiveKeys() {
			out.ActiveKeys = append(out.ActiveKeys, &ipcpb.PlaybackGrantKey{Kid: key.GetKeyId(), PublicKeyPem: key.GetPublicKeyPem()})
		}
	}
	return out
}

// offerPlaybackGrant sends the stream's grant to the edge that just admitted a
// viewer, once per stream per control connection. It runs before the
// PLAY_REWRITE answer is sent, on the same stream, so the edge holds the grant
// when the viewer's next request arrives.
func (p *Processor) offerPlaybackGrant(nodeID, requested string, local localPlaybackAuthority) {
	if nodeID == "" || local.target == nil || local.object.Authority == nil {
		return
	}
	grant := playbackGrantFromLocal(local, requested)
	if _, err := p.playbackGrantDelivery().Offer(nodeID, grant); err != nil {
		p.logger.WithError(err).WithFields(logging.Fields{
			"node_id": nodeID, "internal_name": grant.GetInternalName(),
		}).Warn("Playback grant not delivered; the edge fetches it itself")
	}
}

// PlaybackGrantForStream answers an edge's grant fetch for one Mist stream.
// A denial by the signed authority is returned as a revoked grant, except a
// spent prepaid balance, which blocks new sessions and leaves running ones; a
// cell holding no current authority returns an error and issues nothing.
func (p *Processor) PlaybackGrantForStream(ctx context.Context, nodeID string, internalName string) (*ipcpb.PlaybackGrant, error) {
	local, found, err := p.resolveReadyLocalPlayback(ctx, internalName, false)
	if IsLocalAuthorityDenied(err) {
		if local.object.Authority.GetLifecycle() == mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE &&
			sharedauthority.PrepaidBalanceSpent(local.tenant.Authority) {
			if !p.nodeMayHoldPlaybackGrant(ctx, nodeID, local.object.Authority.GetTenantId(), local.tenant.Authority) {
				return nil, errPlaybackGrantNodeNotEntitled
			}
			local.target = localStreamTarget(local.object.Authority, local.tenant.Authority)
			grant := playbackGrantFromLocal(local, "")
			grant.NewSessionsBlocked = true
			return bindPlaybackGrantRuntime(ctx, nodeID, local, grant)
		}
		return &ipcpb.PlaybackGrant{InternalName: internalName, Revoked: true, RevokedReason: "signed authority denies playback"}, nil
	}
	if err != nil {
		return nil, err
	}
	if !found || local.target == nil {
		return nil, errNoPlaybackGrant
	}
	if !p.nodeMayHoldPlaybackGrant(ctx, nodeID, local.info.TenantID, local.tenant.Authority) {
		return nil, errPlaybackGrantNodeNotEntitled
	}
	grant := playbackGrantFromLocal(local, "")
	// An unverified account's sessions are owner previews, which only
	// Foghorn can verify; the edge admits no new session on its own.
	if local.tenant.Authority.GetAccountUnverified() {
		grant.NewSessionsBlocked = true
	}
	return bindPlaybackGrantRuntime(ctx, nodeID, local, grant)
}

// errPlaybackGrantNodeNotEntitled refuses a grant to an edge whose cluster may
// not serve the stream's tenant.
var errPlaybackGrantNodeNotEntitled = errors.New("node's cluster may not serve this stream's tenant")

// nodeMayHoldPlaybackGrant decides whether a requesting edge may hold a stream's
// grant. A grant carries the tenant's playback policy (JWT keys, audiences,
// required claims, allowed origins) and subscribes the edge to its updates, and
// any edge may ask for any internal name, so the edge's authenticated cluster
// must be one the signed tenant authority lets serve playback. An empty node is
// the authority-change push, which only reaches edges already holding a grant.
// The predicate is the one USER_NEW admits viewers under, over the tenant's
// signed cluster grants rather than their health-filtered routing view.
func (p *Processor) nodeMayHoldPlaybackGrant(ctx context.Context, nodeID, tenantID string, tenant *mediaauthoritypb.TenantAuthority) bool {
	if nodeID == "" {
		return true
	}
	cluster := strings.TrimSpace(p.resolveNodeClusterIDWithContext(ctx, nodeID))
	return cluster != "" && tenantID != "" && p.viewerClusterAccess != nil &&
		p.viewerClusterAccess(cluster, tenantID, tenant.GetOfficialClusterId(), localClusterPeers(tenant))
}

// Authority grants and physical source bindings have separate lifetimes. A
// policy refresh must retain the serving node's current buffer identity.
func bindPlaybackGrantRuntime(ctx context.Context, nodeID string, local localPlaybackAuthority, grant *ipcpb.PlaybackGrant) (*ipcpb.PlaybackGrant, error) {
	if local.target.ContentType != "live" {
		return grant, nil
	}
	return bindPlaybackGrantSource(ctx, nodeID, local.target.InternalName, grant)
}

func bindPlaybackGrantSource(ctx context.Context, nodeID, internal string, grant *ipcpb.PlaybackGrant) (*ipcpb.PlaybackGrant, error) {
	if nodeID == "" || grant.GetRevoked() || control.StreamRegistryInstance == nil {
		return grant, nil
	}
	runtime, err := playbackSourceRuntime(ctx, grant.GetTenantId(), internal, nodeID)
	if err != nil {
		return nil, err
	}
	grant.InternalName = runtime
	return grant, nil
}

func playbackSourceRuntime(ctx context.Context, tenant, internal, node string) (string, error) {
	runtime, err := control.StreamRegistryInstance.NodeRuntimeName(ctx, tenant, mist.ExtractInternalName(internal), node)
	// A direct pull starts only after the first viewer is admitted. Its signed
	// playback authority names the unstarted source; no physical binding exists yet.
	if errors.Is(err, control.ErrUnknownStream) && strings.HasPrefix(internal, "pull+") {
		return internal, nil
	}
	return runtime, err
}

// PlaybackAuthorityBus carries authority announcements between the cell's
// Foghorn replicas (the shared state changelog).
type PlaybackAuthorityBus interface {
	AnnouncePlaybackAuthorityChange(state.PlaybackAuthorityChange)
}

// SetPlaybackAuthorityBus replaces the replicas' announcement bus.
func (p *Processor) SetPlaybackAuthorityBus(bus PlaybackAuthorityBus) {
	p.playbackAuthorityBus = bus
}

func (p *Processor) authorityBus() PlaybackAuthorityBus {
	if p.playbackAuthorityBus != nil {
		return p.playbackAuthorityBus
	}
	return state.DefaultManager()
}

// onPlaybackAuthorityApplied runs after this replica applied an authority. The
// replica pushes the changed grant to the edges it holds control streams for,
// and announces the apply so every other replica does the same for its own
// edges: an edge's grant must follow a revocation whichever replica applied
// it and whichever replica granted it.
func (p *Processor) onPlaybackAuthorityApplied(result localauthority.ApplyResult) {
	if p.mediaAuthorityStore == nil || (result.Kind != "media_object" && result.Kind != "tenant") {
		return
	}
	change := state.PlaybackAuthorityChange{Kind: result.Kind, InternalName: strings.TrimSpace(result.InternalName), TenantID: result.TenantID}
	p.pushPlaybackGrantUpdates(change, "local")
	p.authorityBus().AnnouncePlaybackAuthorityChange(change)
}

// HandlePeerPlaybackAuthorityChange pushes the changed grant to this
// replica's edges after another replica applied an authority.
func (p *Processor) HandlePeerPlaybackAuthorityChange(change state.PlaybackAuthorityChange) {
	p.pushPlaybackGrantUpdates(change, "peer")
}

// pushPlaybackGrantUpdates sends the new grant of every stream an applied
// authority touches to the edges this replica holds control streams for that
// hold one: an object apply for that stream, a tenant apply for all of the
// tenant's granted streams. One push per stream per edge carries a renewal or
// a policy change to all of the stream's sessions there.
func (p *Processor) pushPlaybackGrantUpdates(change state.PlaybackAuthorityChange, origin string) {
	if p.mediaAuthorityStore == nil {
		return
	}
	delivery := p.playbackGrantDelivery()
	var streams []string
	switch change.Kind {
	case "media_object":
		if change.InternalName != "" {
			streams = delivery.HeldStreams(change.InternalName, "")
		}
	case "tenant":
		if change.TenantID != "" {
			streams = delivery.HeldStreams("", change.TenantID)
		}
	}
	if len(streams) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), playbackGrantPushTimeout)
		defer cancel()
		for _, name := range streams {
			holders := delivery.Holders(name)
			if len(holders) == 0 {
				continue
			}
			policyGrant, err := p.PlaybackGrantForStream(ctx, "", name)
			if err != nil {
				p.logger.WithError(err).WithField("internal_name", name).Info("Applied authority yields no playback grant; edges keep their grant until it expires")
				continue
			}
			for _, nodeID := range holders {
				grant := proto.CloneOf(policyGrant)
				if strings.HasPrefix(grant.GetInternalName(), "live+") || strings.HasPrefix(grant.GetInternalName(), "pull+") {
					grant, err = bindPlaybackGrantSource(ctx, nodeID, grant.GetInternalName(), grant)
				}
				if err != nil {
					p.logger.WithError(err).WithFields(logging.Fields{"internal_name": name, "node_id": nodeID}).
						Info("Applied authority yields no playback grant; edges keep their grant until it expires")
					continue
				}
				sent, err := delivery.Offer(nodeID, grant)
				if err != nil {
					p.logger.WithError(err).WithFields(logging.Fields{
						"node_id": nodeID, "internal_name": grant.GetInternalName(),
					}).Warn("Playback grant update not delivered; the edge fetches it on its next reconnect")
					continue
				}
				if !sent {
					continue
				}
				p.logger.WithFields(logging.Fields{
					"node_id": nodeID, "internal_name": grant.GetInternalName(), "authority_apply": origin,
					"object_authority_version": grant.GetObjectAuthorityVersion(), "revoked": grant.GetRevoked(),
				}).Info("Playback grant pushed on an authority change")
			}
		}
	}()
}
