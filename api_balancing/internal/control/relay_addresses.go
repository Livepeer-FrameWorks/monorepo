package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	localauthority "frameworks/api_balancing/internal/mediaauthority"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/noderelay"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// relayDecisionLifetime is the longest that a node may keep a decision that
// allows private addresses. It ends sooner when the facts behind it do.
const relayDecisionLifetime = 5 * time.Minute

var (
	errRelayFactsUnavailable = errors.New("signed authority for relay addresses is unavailable")
	// errRelayReadFailed marks a read that failed or timed out. It is no
	// refusal, as it says nothing about the facts.
	errRelayReadFailed = errors.New("facts for relay addresses could not be read")

	relayDTSC atomic.Pointer[noderelay.DTSC]

	// relayOfficial is the last list of official clusters. Unlike
	// IsPlatformSharedCluster it has no configured clusters and keeps classes.
	relayOfficial atomic.Pointer[relayOfficialClusters]

	// relayTenantAuthority reads the signed authority of a tenant. It never
	// calls the control plane.
	relayTenantAuthority = readRelayTenantAuthority
)

func init() { relayDTSC.Store(noderelay.NewDTSC()) }

// RelaySource is the cluster of the node that another node reads from.
type RelaySource struct {
	ClusterID string
	// ControlCellID is the cell that named the cluster. It is empty for a node
	// that is registered in this cell.
	ControlCellID string
	// PeerClusterID is set instead when a cell was reached through one of its
	// clusters, or by its own ID.
	PeerClusterID string
}

// LocalRelaySource returns the registered cluster of a node of this cell.
func LocalRelaySource(nodeID string) RelaySource {
	return RelaySource{ClusterID: registeredCluster(nodeID)}
}

// RelayDecision says whether a connection between two nodes may use private
// addresses, and until when that may be assumed. The zero value allows public
// addresses only.
type RelayDecision struct {
	PrivateAllowed bool
	ValidUntil     time.Time
}

// DecideRelay decides for one tenant's media that destNodeID reads from source.
// The clusters' owners come from the tenant's signed authority on this cell and
// the destination's cluster from its registration. Nothing that the source's
// side reports can allow private addresses, and anything missing allows none.
func DecideRelay(ctx context.Context, tenantID string, source RelaySource, destNodeID string) RelayDecision {
	decision, err := decideRelay(ctx, tenantID, source, destNodeID)
	if err != nil {
		return RelayDecision{}
	}
	return decision
}

// decideRelay also returns errRelayReadFailed when the authority could not be
// read. The decision then allows public addresses only.
func decideRelay(ctx context.Context, tenantID string, source RelaySource, destNodeID string) (RelayDecision, error) {
	destCluster := registeredCluster(destNodeID)
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(source.ClusterID) == "" || destCluster == "" {
		return RelayDecision{}, nil
	}
	authority, validUntil, err := relayTenantAuthority(ctx, tenantID)
	if localauthority.IsStoreReadError(err) {
		return RelayDecision{}, fmt.Errorf("%w: %w", errRelayReadFailed, err)
	}
	if err != nil {
		return RelayDecision{}, nil //nolint:nilerr // Facts that are missing or invalid allow no private addresses.
	}
	now := time.Now()
	sourceGrant := relayClusterGrant(authority, source.ClusterID, now)
	destGrant := relayClusterGrant(authority, destCluster, now)
	if peer := strings.TrimSpace(source.PeerClusterID); peer != "" {
		source.ControlCellID = peer
		if grant := relayClusterGrant(authority, peer, now); grant != nil {
			source.ControlCellID = grant.GetControlCellId()
			if strings.TrimSpace(source.ControlCellID) == "" {
				return RelayDecision{}, nil
			}
		}
	}
	if sourceGrant == nil || destGrant == nil ||
		(source.ControlCellID != "" && !strings.EqualFold(strings.TrimSpace(source.ControlCellID), sourceGrant.GetControlCellId())) {
		return RelayDecision{}, nil
	}
	official := relayOfficial.Load()
	sourceFacts := official.facts(sourceGrant.GetClusterId(), sourceGrant.GetOwnerTenantId(), sourceGrant.GetClusterClass(), now)
	destFacts := official.facts(destGrant.GetClusterId(), destGrant.GetOwnerTenantId(), destGrant.GetClusterClass(), now)
	if !noderelay.PrivateAddressesAllowed(sourceFacts, destFacts) {
		return RelayDecision{}, nil
	}
	decision := RelayDecision{PrivateAllowed: true, ValidUntil: earliest(now.Add(relayDecisionLifetime), validUntil)}
	for _, grant := range []*mediaauthoritypb.TenantClusterGrant{sourceGrant, destGrant} {
		if grant.GetExpiresAt() != nil {
			decision.ValidUntil = earliest(decision.ValidUntil, grant.GetExpiresAt().AsTime())
		}
	}
	if sourceFacts.OfficialKnown {
		decision.ValidUntil = earliest(decision.ValidUntil, official.expires())
	}
	return decision, nil
}

// RelaySourceURL returns the DTSC URL to send for a source at raw, checked under
// decision. It must be the last step before the URL is sent. literal asks for an
// address instead of a name also when private addresses are allowed, because
// MistServer refuses private names for some streams. A name that cannot be
// resolved here is then kept, as it may resolve in the node's own network.
func RelaySourceURL(ctx context.Context, raw string, decision RelayDecision, literal bool) (string, error) {
	dtsc := relayDTSC.Load()
	resolved, err := dtsc.SourceURL(ctx, raw, noderelay.DTSCOptions{PrivateAllowed: decision.PrivateAllowed, Literal: literal})
	if literal && decision.PrivateAllowed && errors.Is(err, noderelay.ErrUnavailable) && ctx.Err() == nil {
		return dtsc.SourceURL(ctx, raw, noderelay.DTSCOptions{PrivateAllowed: true})
	}
	return resolved, err
}

// InboundPullSourceURL returns the URL that destNodeID may read a recorded pull
// from. The record keeps the URL that the source's side gave, which placement
// and the source's own admission compare, so this decides again on every use.
func InboundPullSourceURL(ctx context.Context, streamName, destNodeID string, pull InboundPull) (string, error) {
	var source RelaySource
	switch {
	case pull.SourceMediaClusterID != "" && pull.SourceClusterID != "":
		source = RelaySource{ClusterID: pull.SourceMediaClusterID, ControlCellID: pull.SourceClusterID}
	case pull.SourceClusterID != "" && pull.SourceClusterID == localControlCellID:
		source = LocalRelaySource(pull.SourceNodeID)
	}
	decision := RelayDecision{}
	if pull.DestNodeID == destNodeID && (pull.DestClusterID == "" || pull.DestClusterID == registeredCluster(destNodeID)) {
		decision = DecideRelay(ctx, pull.TenantID, source, destNodeID)
	}
	return RelaySourceURL(ctx, pull.DTSCURL, decision, RelayNeedsLiteral(streamName))
}

// DecideRelayFetch decides for media that destNodeID's sidecar fetches from
// source over HTTP. ok is false when the fetch may only use public addresses
// and that sidecar cannot check them, so it must not get the source's URL.
func DecideRelayFetch(ctx context.Context, tenantID string, source RelaySource, destNodeID string) (decision RelayDecision, ok bool) {
	decision = DecideRelay(ctx, tenantID, source, destNodeID)
	if decision.PrivateAllowed {
		return decision, true
	}
	features, known := NodeControlFeatures(ctx, destNodeID)
	return decision, known && features.NodeFetchPolicy
}

// peerRelayTTLSeconds bounds an answer with a peer by its grant and, when it
// allows private addresses, by the decision.
func peerRelayTTLSeconds(decision RelayDecision) int64 {
	ttl := max(relayGrantTTL-30*time.Second, time.Minute)
	if decision.PrivateAllowed {
		ttl = min(ttl, time.Until(decision.ValidUntil))
	}
	return max(int64(ttl.Seconds()), 1)
}

// RelayNeedsLiteral reports a stream without a prefix. A node can lack its
// configuration page, and MistServer then refuses private names for it.
func RelayNeedsLiteral(streamName string) bool { return !strings.Contains(streamName, "+") }

func registeredCluster(nodeID string) string {
	if strings.TrimSpace(nodeID) == "" {
		return ""
	}
	node := state.DefaultManager().GetNodeState(nodeID)
	if node == nil {
		return ""
	}
	return strings.TrimSpace(node.ClusterID)
}

func readRelayTenantAuthority(ctx context.Context, tenantID string) (*mediaauthoritypb.TenantAuthority, time.Time, error) {
	store := LocalMediaAuthorityStore()
	if store == nil {
		return nil, time.Time{}, errRelayFactsUnavailable
	}
	snapshot, err := store.TenantSource(ctx, tenantID)
	if err != nil {
		return nil, time.Time{}, err
	}
	// Facts that are only due for a refresh stay usable during an outage.
	if snapshot.Freshness != localauthority.FreshnessValid && snapshot.Freshness != localauthority.FreshnessSoftExpired ||
		snapshot.Authority.GetLifecycle() != mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE {
		return nil, time.Time{}, errRelayFactsUnavailable
	}
	return snapshot.Authority, snapshot.ValidUntil, nil
}

func relayClusterGrant(authority *mediaauthoritypb.TenantAuthority, clusterID string, now time.Time) *mediaauthoritypb.TenantClusterGrant {
	for _, grant := range authority.GetEffectiveClusterGrants() {
		if grant.GetClusterId() == clusterID && (grant.GetExpiresAt() == nil || now.Before(grant.GetExpiresAt().AsTime())) {
			return grant
		}
	}
	return nil
}

type relayOfficialCluster struct{ ownerTenantID, class string }

type relayOfficialClusters struct {
	clusters map[string]relayOfficialCluster
	readAt   time.Time
}

// storeRelayOfficialClusters replaces the list with the active official
// clusters that Quartermaster reports.
func storeRelayOfficialClusters(clusters []*quartermasterpb.InfrastructureCluster) {
	official := &relayOfficialClusters{clusters: make(map[string]relayOfficialCluster), readAt: time.Now()}
	for _, cluster := range clusters {
		if id := strings.TrimSpace(cluster.GetClusterId()); id != "" && cluster.GetIsPlatformOfficial() && cluster.GetIsActive() {
			official.clusters[id] = relayOfficialCluster{ownerTenantID: cluster.GetOwnerTenantId(), class: cluster.GetClusterClass()}
		}
	}
	relayOfficial.Store(official)
}

func (o *relayOfficialClusters) expires() time.Time { return o.readAt.Add(platformSharedDerivedTTL) }

func (o *relayOfficialClusters) fresh(now time.Time) bool { return o != nil && now.Before(o.expires()) }

// facts adds what the list says about a cluster. The list has to agree with the
// given class: a cluster that it lists under another class is no platform
// cluster, and the disagreement allows nothing.
func (o *relayOfficialClusters) facts(id, owner, class string, now time.Time) noderelay.ClusterFacts {
	facts := noderelay.ClusterFacts{ID: id, OwnerTenantID: owner, Class: class}
	if !o.fresh(now) {
		return facts
	}
	listed, official := o.clusters[id]
	facts.Official, facts.OfficialKnown = official, true
	if official && !strings.EqualFold(strings.TrimSpace(listed.class), strings.TrimSpace(class)) {
		return noderelay.ClusterFacts{}
	}
	return facts
}

func earliest(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
