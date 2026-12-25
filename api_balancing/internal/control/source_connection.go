package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"time"

	"frameworks/api_balancing/internal/state"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// LocalSourceConnectionFence reads authenticated registration identity, not
// telemetry or a node-supplied trigger field. The dispatcher must also fence
// its captured stream before and after source resolution.
func LocalSourceConnectionFence(nodeID, clusterID string) (int64, bool) {
	if registry == nil || nodeID == "" || clusterID == "" {
		return 0, false
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	c := registry.conns[nodeID]
	if c == nil || c.stream == nil || c.superseded.Load() || c.fence <= 0 || c.clusterID != clusterID || c.session().NodeID() != nodeID {
		return 0, false
	}
	return c.fence, true
}

// ErrDestinationNotConnected means the ownership read succeeded and found no
// current control connection for the destination. Any other error from
// DestinationConnectionFence is a failed read that says nothing about the node.
var ErrDestinationNotConnected = errors.New("destination connection ownership is unavailable")

// DestinationConnectionFence uses shared ownership when configured: the selected
// destination can be connected to another Foghorn replica. A failed shared read
// must not fall back to a potentially superseded local registration.
// The caller independently validates the node's signed cluster membership.
func DestinationConnectionFence(ctx context.Context, nodeID, clusterID string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if nodeID == "" || clusterID == "" {
		return 0, errors.New("destination connection identity is required")
	}
	if store := GetRedisStore(); store != nil {
		owner, err := store.GetConnOwner(ctx, nodeID)
		if err != nil {
			return 0, err
		}
		if owner.InstanceID != "" && owner.Fence > 0 {
			return owner.Fence, nil
		}
	} else if fence, ok := LocalSourceConnectionFence(nodeID, clusterID); ok {
		return fence, nil
	}
	return 0, ErrDestinationNotConnected
}

// Admission cannot use the legacy untracked-connection allowance. Both
// checks use the captured registration, including its raw key and incarnation.
func sourceConnectionSessionCurrent(session NodeSession, stream ipcpb.HelmsmanControl_ConnectServer) bool {
	if registry == nil || stream == nil || session.NodeID() == "" || session.ClusterID == "" {
		return false
	}
	key := session.RawNodeID
	if key == "" {
		key = session.NodeID()
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	c := registry.conns[key]
	return c != nil && c.stream == stream && !c.superseded.Load() && c.fence == session.Fence &&
		c.clusterID == session.ClusterID && c.session().NodeID() == session.NodeID()
}

type connAuthority int

const (
	// connAuthorityLost: another connection holds the node, or its key was refused.
	connAuthorityLost connAuthority = iota
	// connAuthorityUnreadable: shared ownership could not be read.
	connAuthorityUnreadable
	// connAuthorityUnclaimed: no equal or newer connection holds the node. An
	// expired or evicted ownership key looks like this until the next heartbeat.
	connAuthorityUnclaimed
	connAuthorityConfirmed
)

const (
	connAuthorityReadTimeout      = 2 * time.Second
	publisherAuthorityReadTimeout = 500 * time.Millisecond
	// ConnAuthorityCheckInterval bounds how long a silent stream stays open
	// after another replica takes over its node or refuses its key.
	ConnAuthorityCheckInterval = 5 * time.Second
	// nodeIdentityRefusedTTL spans many check intervals on every replica. A
	// later control-plane acceptance of the key clears the marker sooner.
	nodeIdentityRefusedTTL = 2 * time.Minute
)

var errConnAuthorityUnconfirmed = status.Error(codes.FailedPrecondition, "control connection ownership is unconfirmed")

// readConnAuthority decides from this replica's registry and the cell's shared
// ownership. Without a shared store, the registry is the only owner record.
// Local currency is checked after the read because a reconnect can land during it.
func readConnAuthority(ctx context.Context, nodeID string, c *conn, timeout time.Duration) connAuthority {
	result := connAuthorityConfirmed
	if store := GetRedisStore(); store != nil {
		readCtx, cancel := context.WithTimeout(ctx, timeout)
		owner, refused, err := store.GetConnAuthority(readCtx, nodeID, c.identityDigest)
		cancel()
		switch {
		case err != nil:
			result = connAuthorityUnreadable
		case refused || owner.Fence > c.fence:
			result = connAuthorityLost
		case owner.InstanceID != GetInstanceID() || owner.Fence != c.fence:
			result = connAuthorityUnclaimed
		}
	}
	if c.superseded.Load() || !connIsCurrentlyRegistered(nodeID, c) {
		return connAuthorityLost
	}
	return result
}

// sendConnCredential is the only sender for ConfigSeeds, publisher sessions and
// balancer capabilities. The authority check and the Send share sendGate, as in
// every fenced dispatch. Private keys and sessions need confirmed ownership;
// refusing one leaves whatever the edge has already applied. A balancer
// capability only authorizes this node's source lookup and expires within hours,
// so it keeps rotating unless ownership is lost.
func sendConnCredential(nodeID string, c *conn, msg *ipcpb.ControlMessage) error {
	authority, err := func() (connAuthority, error) {
		c.sendGate.Lock()
		defer c.sendGate.Unlock()
		authority := readConnAuthority(context.Background(), nodeID, c, connAuthorityReadTimeout)
		if authority == connAuthorityLost {
			return authority, nil
		}
		if msg.GetBalancerCapabilityUpdate() == nil && authority != connAuthorityConfirmed {
			return authority, errConnAuthorityUnconfirmed
		}
		return authority, c.stream.Send(msg)
	}()
	if authority != connAuthorityLost {
		return err
	}
	endDisownedConn(nodeID, c)
	if _, current := currentNodeSession(nodeID); current {
		return ErrConnSuperseded
	}
	return ErrNotConnected
}

// endDisownedConn closes one connection incarnation and unregisters it if it
// is still the current one.
func endDisownedConn(nodeID string, c *conn) {
	retireConn(c)
	cleanupControlDisconnect(nodeID, c.canonicalID, c.stream, registry.log)
}

// StartConnAuthorityLoop closes local streams whose node moved to another
// replica or whose key was refused, including streams that send nothing.
func StartConnAuthorityLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			closeDisownedConns(ctx)
		}
	}
}

func closeDisownedConns(ctx context.Context) {
	if registry == nil || GetRedisStore() == nil {
		return
	}
	registry.mu.RLock()
	conns := maps.Clone(registry.conns)
	registry.mu.RUnlock()
	for nodeID, c := range conns {
		switch readConnAuthority(ctx, nodeID, c, connAuthorityReadTimeout) {
		case connAuthorityLost:
			registry.log.WithField("node_id", nodeID).Warn("Closing Helmsman control stream that no longer owns its node")
			endDisownedConn(nodeID, c)
		case connAuthorityUnreadable:
			return
		case connAuthorityUnclaimed, connAuthorityConfirmed:
		}
	}
}

// nodeIdentityDigest names a proven node key. A node ID in a registration is
// only asserted, so refusals never select a connection by it.
func nodeIdentityDigest(publicKey []byte) string {
	digest := sha256.Sum256(publicKey)
	return hex.EncodeToString(digest[:])
}

// endRefusedIdentity ends every stream this cell holds for a refused key: the
// marker reaches the other replicas, and local streams close here.
func endRefusedIdentity(ctx context.Context, identityDigest string) error {
	var err error
	if store := GetRedisStore(); store != nil {
		err = store.MarkNodeIdentityRefused(ctx, identityDigest, nodeIdentityRefusedTTL)
	}
	registry.mu.RLock()
	conns := maps.Clone(registry.conns)
	registry.mu.RUnlock()
	for nodeID, c := range conns {
		if c.identityDigest == identityDigest {
			// An announced restart must not keep a refused node routable.
			state.DefaultManager().ClearNodePendingReconnect(nodeID)
			endDisownedConn(nodeID, c)
		}
	}
	return err
}

// endReplacedIdentities refuses every other key this cell knows for a node that
// enrolled with a new one. Ownership alone does not keep an old key out: a
// stream on another replica can restore it when the new connection is gone
// before that replica's next check. The saved admission names the old key, so
// this runs before the admission is replaced.
func endReplacedIdentities(ctx context.Context, canonicalNodeID, currentDigest string) error {
	identities, err := heldNodeIdentities(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for digest := range identities[canonicalNodeID] {
		if digest != currentDigest {
			failures = append(failures, endRefusedIdentity(ctx, digest))
		}
	}
	return errors.Join(failures...)
}

// DestinationPublisherRuntimeFence refuses nodes whose current authenticated
// session cannot interpret isolated runtime names. Unknown is not compatible.
func DestinationPublisherRuntimeFence(ctx context.Context, nodeID, clusterID string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if nodeID == "" || clusterID == "" {
		return 0, ErrDestinationNotConnected
	}
	if store := GetRedisStore(); store != nil {
		owner, protocol, err := store.GetConnOwnerProtocol(ctx, nodeID)
		if err != nil {
			return 0, err
		}
		if owner.InstanceID != "" && owner.Fence > 0 && protocol.ClusterID == clusterID && ControlFeaturesForProtocol(protocol.ProtocolVersion).IsolatedPublisherRuntime {
			return owner.Fence, nil
		}
	} else if session, ok := currentNodeSession(nodeID); ok && session.ClusterID == clusterID && ControlFeaturesForProtocol(session.ProtocolVersion).IsolatedPublisherRuntime {
		if fence, ok := LocalSourceConnectionFence(nodeID, clusterID); ok {
			return fence, nil
		}
	}
	return 0, ErrDestinationNotConnected
}
