package control

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"frameworks/api_balancing/internal/appconfig"
	"frameworks/api_balancing/internal/artifactoutbox"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/domainevents"
	"frameworks/api_balancing/internal/identity"
	"frameworks/api_balancing/internal/ingesterrors"
	"frameworks/api_balancing/internal/state"
	"frameworks/api_balancing/internal/storage"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	navclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/navigator"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	pkgdns "github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/nodeidentity"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	dnspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/dns"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	foghornrelaypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_relay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/version"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func streamCtx() context.Context { return context.Background() }

func categorizeEnrollmentError(err error) bool {
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	switch st.Code() {
	case codes.Unauthenticated, codes.PermissionDenied, codes.InvalidArgument:
		return true
	default:
		return false
	}
}

func enrollmentRotationRequired(err error) bool {
	st, ok := status.FromError(err)
	return ok && st.Code() == codes.PermissionDenied && strings.Contains(st.Message(), "explicit rotation is required")
}

var edgeIdentityPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)

func platformRootDomain() string {
	rootDomain := pkgdns.NormalizeDomainScope(appconfig.Current().PlatformRootDomain)
	if rootDomain == "" {
		rootDomain = "frameworks.network"
	}
	return rootDomain
}

func normalizePreferredEdgeNodeID(raw string) string {
	candidate := strings.ToLower(strings.TrimSpace(raw))
	if candidate == "" {
		return ""
	}
	if idx := strings.Index(candidate, "."); idx > 0 {
		candidate = candidate[:idx]
	}
	candidate = pkgdns.SanitizeLabel(candidate)
	if !edgeIdentityPattern.MatchString(candidate) {
		return ""
	}
	return candidate
}

func buildBootstrapEdgeNodeRequest(_ context.Context, reg *ipcpb.Register, nodeID, peerAddr, token, targetClusterID string, servedClusterIDs []string) *quartermasterpb.BootstrapEdgeNodeRequest {
	req := &quartermasterpb.BootstrapEdgeNodeRequest{Token: token, Hostname: nodeID, ServedClusterIds: servedClusterIDs}
	if ip := controlPeerIP(peerAddr); ip != "" {
		req.Ips = []string{ip}
		req.ClientIp = ip
	}
	if reg != nil {
		req.NodeIdentityPublicKeyEd25519 = append([]byte(nil), reg.GetNodeIdentityPublicKeyEd25519()...)
		req.RotateNodeIdentity = reg.GetNodeIdentityRotationRequested()
	}
	if strings.TrimSpace(targetClusterID) != "" {
		targetCluster := strings.TrimSpace(targetClusterID)
		req.TargetClusterId = &targetCluster
	}

	if reg != nil && reg.Fingerprint != nil {
		fp := reg.Fingerprint
		if v := fp.GetLocalIpv4(); len(v) > 0 {
			req.LocalIpv4 = append(req.LocalIpv4, v...)
		}
		if v := fp.GetLocalIpv6(); len(v) > 0 {
			req.LocalIpv6 = append(req.LocalIpv6, v...)
		}
		if fp.GetMacsSha256() != "" {
			s := fp.GetMacsSha256()
			req.MacsSha256 = &s
		}
		if fp.GetMachineIdSha256() != "" {
			s := fp.GetMachineIdSha256()
			req.MachineIdSha256 = &s
		}
	}

	return req
}

func sendControlError(stream ipcpb.HelmsmanControl_ConnectServer, code, message string) error {
	return stream.Send(&ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_Error{Error: &ipcpb.ControlError{Code: code, Message: message}},
	})
}

// Registry holds active Helmsman control streams keyed by node_id
type Registry struct {
	mu    sync.RWMutex
	conns map[string]*conn
	log   logging.Logger
}

type conn struct {
	admissionToken []byte
	stream         ipcpb.HelmsmanControl_ConnectServer
	last           time.Time
	// registeredAt is when this control connection began. A stream the node's snapshots have not
	// listed since then may have ended while no connection carried Helmsman's own vanish report.
	registeredAt time.Time
	// rawNodeID is the registry key the node heartbeats under (the id it self-asserted at Register). Kept so the
	// server-owned NodeSession (see nodeSession) can carry BOTH the raw and canonical ids without a registry
	// reverse-lookup.
	rawNodeID     string
	peerAddr      string
	canonicalID   string // node ID after fingerprint/enrollment resolution (may differ from registry key)
	clusterID     string
	ownerTenantID string
	relayBaseURL  string // base URL Mist on this node uses to reach Helmsman's /internal/artifact/* relay
	// protocolVersion is the control-protocol version this sidecar declared at registration
	// (Register.control_protocol_version). It gates protocol-dependent dispatch — notably staged freeze —
	// on an OBSERVED capability rather than a per-request self-asserted flag. 0 = a pre-staged-freeze sidecar.
	protocolVersion        int32
	ingestReconcileRunning atomic.Bool
	// fence is the monotonic ownership fence issued to THIS control connection at registration. It
	// orders whole-node artifact reports across reconnects (a later connection ranks strictly
	// higher) and is used to write a terminal watermark tombstone when the connection is evicted.
	fence int64
	// identityDigest names the node key this connection proved at registration.
	identityDigest string
	// blockedAddresses is the list last sent on this connection, nil before the
	// first.
	blockedAddresses atomic.Pointer[[]string]
	// installedPackages is the serialized list last sent on this connection,
	// nil before the first.
	installedPackages atomic.Pointer[string]
	// mistRequestLogin is what this connection reported in Register.mist_request_login.
	// It is never stored anywhere that outlives the connection.
	mistRequestLogin bool
	// updateConnectionID is what the stream announced in
	// ControlCapabilities.update_connection_id; every update sent on this
	// connection carries it.
	updateConnectionID string
	// updateResultsUnusable is what this connection reported in
	// Register.update_results_unusable: its Helmsman cannot keep an update
	// result, so no update starts over it.
	updateResultsUnusable bool
	// telemetryExpiresAt is the Unix expiry of the telemetry token in the last
	// ConfigSeed sent on this connection; 0 when none carried one.
	telemetryExpiresAt atomic.Int64
	// release is closed once when this connection is retired, this instance shuts down, or the node's
	// cluster control moves to another Foghorn cell; the Connect loop then ends the stream so
	// Helmsman redials.
	release     chan struct{}
	releaseOnce sync.Once
	// superseded is set the moment this connection is removed or replaced in the registry, UNDER sendGate.
	superseded atomic.Bool
	// sendGate serializes a dispatch's (check-superseded → Send) against retirement's (set-superseded). Holding
	// it makes the superseded check and the Send atomic w.r.t. a reconnect retiring the connection, so a
	// command is never transmitted over a connection a reconnect has already retired. *conn is always
	// heap-allocated and shared by pointer, so the mutex is never copied.
	sendGate sync.Mutex
}

// NodeSession is the server-owned, authenticated identity of a control connection. It is built from the values
// Quartermaster resolved at Register (fingerprint/enrollment + cluster reconcile) and is immutable for the
// connection's lifetime — handlers use it INSTEAD of re-deriving identity from node-reported NodeState (which a
// reconnect can race) or trusting payload identity fields.
//
// The owner tenant is used only for node-scoped telemetry and opaque raw webhooks.
// Media tenant provenance is always resolved per resource (job/stream/artifact).
type NodeSession struct {
	RawNodeID       string // registry key the node heartbeats under
	CanonicalNodeID string // node id after fingerprint/enrollment resolution
	OwnerTenantID   string // authenticated node owner; never media provenance
	ClusterID       string // authoritative virtual cluster (server-resolved at enrollment, never payload)
	Fence           int64  // monotonic ownership fence for this connection generation
	ProtocolVersion int32
}

// NodeID returns the id handlers should attribute effects to: the canonical id when resolution produced one,
// else the raw registry key.
func (s NodeSession) NodeID() string {
	if strings.TrimSpace(s.CanonicalNodeID) != "" {
		return s.CanonicalNodeID
	}
	return s.RawNodeID
}

// session snapshots the connection's authenticated identity. Callers hold no lock; the fields are written once
// during Register (before the conn is dispatch-visible) and only read thereafter.
// session returns the connection's immutable authenticated identity. The identity fields are set ONCE during
// Register — after fingerprint/enrollment resolves the canonical node + cluster and BEFORE the conn is published
// into registry.conns — and never mutated after, so any dispatch-visible conn always carries a complete session.
func (c *conn) session() NodeSession {
	return NodeSession{
		RawNodeID:       c.rawNodeID,
		CanonicalNodeID: c.canonicalID,
		ClusterID:       c.clusterID,
		OwnerTenantID:   c.ownerTenantID,
		Fence:           c.fence,
		ProtocolVersion: c.protocolVersion,
	}
}

// currentNodeSession returns the authenticated session for the connection currently registered under nodeID.
// ok=false when there is no current connection (the node isn't connected here). This is the authoritative
// identity source for handlers, replacing race-prone GetNodeState-for-identity lookups.
func currentNodeSession(nodeID string) (NodeSession, bool) {
	if registry == nil {
		return NodeSession{}, false
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return NodeSession{}, false
	}
	return c.session(), true
}

// scheduleReconnectPushTargetRearm drains restart recovery in bounded
// transactions after registration has published the authenticated connection.
// A transient database error is retried while this exact connection fence is
// current; a newer reconnect supersedes the worker without shared state.
func scheduleReconnectPushTargetRearm(nodeID string, connectionFence int64, instanceID string, logger logging.Logger) {
	go func() {
		backoff := time.Second
		var total int64
		for {
			session, current := currentNodeSession(nodeID)
			if !current || session.Fence != connectionFence {
				return
			}
			batchCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			rearmed, examined, err := requeueActivePushTargetActivationsForNodeBatch(batchCtx, nodeID, connectionFence, instanceID)
			cancel()
			if err != nil {
				incRestreamReconcile("reconnect", "batch_failed")
				logger.WithError(err).WithField("node_id", nodeID).Warn("Active push-target restart recovery batch failed")
				timer := time.NewTimer(backoff)
				<-timer.C
				backoff = min(backoff*2, 30*time.Second)
				continue
			}
			total += rearmed
			backoff = time.Second
			if examined < reconnectPushTargetRearmBatchSize {
				if total > 0 {
					logger.WithFields(logging.Fields{"node_id": nodeID, "activations": total}).
						Info("Re-armed active push-target outputs after Helmsman reconnect")
				}
				return
			}
		}
	}()
}

var scheduleReconnectPushTargetRearmFn = scheduleReconnectPushTargetRearm

func currentControlConn(nodeID string, stream ipcpb.HelmsmanControl_ConnectServer) (*conn, bool) {
	if registry == nil {
		return nil, false
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil || c.stream != stream {
		return nil, false
	}
	return c, true
}

// connIsCurrentlyRegistered reports whether c is STILL the connection the registry maps nodeID to. Send paths
// call this WHILE holding c.sendGate: a replacement publishes the new conn into the registry map BEFORE
// retiring the old one (retireConn runs after the swap, outside registry.mu), so a sender that already fetched
// the old pointer could otherwise pass the superseded check (flag not yet set) and transmit over a stream a
// reconnect has replaced. The registry-generation recheck closes that window without reintroducing the
// registry.mu/sendGate coupling (retireConn never holds registry.mu, so sendGate→registry.mu can't invert).
func connIsCurrentlyRegistered(nodeID string, c *conn) bool {
	if registry == nil || c == nil {
		return false
	}
	registry.mu.RLock()
	cur := registry.conns[nodeID]
	registry.mu.RUnlock()
	return cur == c
}

func controlStreamIsCurrentOrUntracked(nodeID string, stream ipcpb.HelmsmanControl_ConnectServer) bool {
	if registry == nil {
		return true
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return true
	}
	return c.stream == stream
}

// removedConn identifies a control connection dropped from the registry, carrying its ownership fence
// so the conn_owner release matches the EXACT connection and cannot delete a newer owner's key.
type removedConn struct {
	id    string
	fence int64
}

// retireConn marks a connection superseded. Senders hold sendGate across their superseded check AND
// their Send, so this store alone preserves the invariant: a sender either passed its check before
// the store (it was in flight — it completes on the connection it validated) or acquires the gate
// afterward, observes the flag, and aborts. Deliberately does NOT acquire sendGate itself: a Send
// stalled on gRPC flow control holds the gate indefinitely, and retirement (and the registration
// replacing the connection) must never block behind a dead peer's stalled write. Closing release
// after the store lets the Connect loop end a retired stream that never sends another message.
func retireConn(c *conn) {
	c.superseded.Store(true)
	c.releaseControl()
}

func removeCurrentControlConn(nodeID, canonicalID string, stream ipcpb.HelmsmanControl_ConnectServer) []removedConn {
	if registry == nil {
		return nil
	}
	removed := make([]removedConn, 0, 2)
	toRetire := make([]*conn, 0, 2)
	registry.mu.Lock()
	if c, ok := registry.conns[nodeID]; ok && c.stream == stream {
		delete(registry.conns, nodeID)
		toRetire = append(toRetire, c)
		removed = append(removed, removedConn{id: nodeID, fence: c.fence})
	}
	if canonicalID != "" && canonicalID != nodeID {
		if c, ok := registry.conns[canonicalID]; ok && c.stream == stream {
			delete(registry.conns, canonicalID)
			toRetire = append(toRetire, c)
			removed = append(removed, removedConn{id: canonicalID, fence: c.fence})
		}
	}
	registry.mu.Unlock()
	// Retire OUTSIDE registry.mu (see retireConn): the conns are already unlinked, so no new sender can find
	// them; the sendGate alone serializes the superseded-store against a concurrent sender's check+Send.
	for _, c := range toRetire {
		retireConn(c)
	}
	return removed
}

func releaseConnOwnerForDisconnect(nodeID string, fence int64, log logging.Logger) bool {
	rs := GetRedisStore()
	if rs == nil {
		return true
	}
	deleted, err := rs.DeleteConnOwnerIfMatch(context.Background(), nodeID, GetInstanceID(), GetAdvertiseAddr(), fence)
	if err != nil {
		log.WithError(err).WithField("node_id", nodeID).Warn("Failed to clean conn owner in Redis")
		return false
	}
	if deleted {
		return true
	}
	owner, err := rs.GetConnOwner(context.Background(), nodeID)
	if err != nil {
		log.WithError(err).WithField("node_id", nodeID).Warn("Failed to inspect conn owner after disconnect")
		return false
	}
	return owner.InstanceID == ""
}

func cleanupControlDisconnect(nodeID, canonicalID string, stream ipcpb.HelmsmanControl_ConnectServer, log logging.Logger) {
	for _, rc := range removeCurrentControlConn(nodeID, canonicalID, stream) {
		id := rc.id
		if releaseConnOwnerForDisconnect(id, rc.fence, log) {
			// An announced restart (helmsman's "node_restarting" lifecycle
			// event) holds node health until the reconnect deadline: the
			// data plane keeps serving while the sidecar restarts. The conn
			// owner is still released above so the node can reconnect to any
			// HA instance. Unannounced disconnects (crash, SIGKILL) have no
			// armed window and go unhealthy immediately.
			if deadline, ok := state.DefaultManager().NodePendingReconnect(id); ok && time.Now().Before(deadline) {
				log.WithFields(logging.Fields{
					"node_id":  id,
					"deadline": deadline.Format(time.RFC3339),
				}).Info("Deferring disconnect for announced restart")
				deferPendingDisconnect(id, deadline, log)
			} else {
				state.DefaultManager().MarkNodeDisconnected(id)
			}
		}
		ForgetManagedStreamLastSent(id)
		forgetPlaybackGrantsSent(id)
	}
}

// armRestartWindow arms the announced-restart reconnect window for the
// node's registered and canonical identifiers — disconnect cleanup checks
// the window per identifier, and fingerprint resolution can rewrite the id.
// Must run synchronously in the control receive loop: helmsman exits
// ~500ms after announcing, and the async trigger path both races the
// disconnect cleanup and drops triggers from no-longer-current streams.
func armRestartWindow(nodeID string, stream ipcpb.HelmsmanControl_ConnectServer, log logging.Logger) {
	canonicalNodeID := nodeID
	if registry != nil {
		registry.mu.RLock()
		if c, ok := registry.conns[nodeID]; ok && c.stream == stream && c.canonicalID != "" {
			canonicalNodeID = c.canonicalID
		}
		registry.mu.RUnlock()
	}
	deadline := time.Now().Add(state.RestartReconnectWindow())
	state.DefaultManager().SetNodePendingReconnect(nodeID, deadline)
	if canonicalNodeID != nodeID {
		state.DefaultManager().SetNodePendingReconnect(canonicalNodeID, deadline)
	}
	log.WithFields(logging.Fields{
		"node_id":  canonicalNodeID,
		"deadline": deadline.Format(time.RFC3339),
	}).Info("Helmsman announced restart; holding node health for reconnect window")
}

func deferPendingDisconnect(nodeID string, deadline time.Time, log logging.Logger) {
	time.AfterFunc(time.Until(deadline), func() {
		finalizePendingDisconnect(nodeID, log)
	})
}

// finalizePendingDisconnect runs when an announced-restart window expires.
// No-ops when the node already reconnected: the Register path (this
// instance) disarms the window, and a Redis conn owner means the node
// reconnected to another HA instance — a stale unhealthy publish from the
// old owner would fight that instance's healthy state.
func finalizePendingDisconnect(nodeID string, log logging.Logger) {
	if _, ok := state.DefaultManager().NodePendingReconnect(nodeID); !ok {
		return
	}
	if rs := GetRedisStore(); rs != nil {
		if owner, err := rs.GetConnOwner(context.Background(), nodeID); err == nil && owner.InstanceID != "" {
			state.DefaultManager().ClearNodePendingReconnect(nodeID)
			return
		}
	}
	state.DefaultManager().ClearNodePendingReconnect(nodeID)
	state.DefaultManager().MarkNodeDisconnected(nodeID)
	log.WithField("node_id", nodeID).Warn("Announced restart did not reconnect in time; marking node disconnected")
}

// lockedStream serializes Send on a single Helmsman control stream. gRPC's
// ServerStream.SendMsg is NOT safe for concurrent goroutines, but the
// per-message handlers in Connect run as separate `go process*()` goroutines
// and several send on this same bidi stream (the high-frequency
// AuthorizeRelayPull among them). Wrapping the stream once at Connect entry and
// using it everywhere (conn.stream + handler dispatch) funnels every Send
// through this mutex with no call-site changes. Recv is left on the embedded
// stream: concurrent Send+Recv is allowed by gRPC, only concurrent Send+Send is
// not.
type lockedStream struct {
	ipcpb.HelmsmanControl_ConnectServer
	sendMu sync.Mutex
}

func (s *lockedStream) Send(msg *ipcpb.ControlMessage) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.HelmsmanControl_ConnectServer.Send(msg)
}

var registry *Registry
var clipHashResolver func(string) (string, string, error)
var db *sql.DB
var localClusterID string
var localControlCellID string
var servedClusters atomic.Pointer[sync.Map]

// The platform-shared allowlist names the clusters that may serve ANY resolved tenant's durable bytes (the fast path
// in ClusterAccessibleForTenant). It is NOT servedClusters (which only means "this Foghorn operates the cluster"; a
// served cluster can be tenant-dedicated/BYOC). It has two independent sources kept in separate sets so
// revocation works correctly:
//   - platformSharedConfig: operator-declared via FOGHORN_PLATFORM_SHARED_CLUSTERS, set once at startup.
//   - platformSharedDerived: Quartermaster's canonical is_platform_official fact, atomically REPLACED on every
//     refresh (LoadPlatformSharedClusters) so a revoked cluster stops being authorized on the next successful
//     refresh — a set that only accumulated would keep a revoked cluster authorized forever.
//
// Empty (both sets) ⇒ no cluster is platform-shared (that fast path authorizes nothing). Per-tenant, per-cluster serve
// entitlement is enforced separately by ClusterAccessibleForTenant — the tenant's official cluster plus its active
// cluster_cluster_access peer set — so a non-shared cluster still serves a tenant it is specifically entitled to.
var platformSharedConfig atomic.Pointer[sync.Map]
var platformSharedDerived atomic.Pointer[sync.Map]

// platformSharedDerivedAt is the time.Time of the last SUCCESSFUL derived refresh (nil = never). It stores a
// full time.Time (with its MONOTONIC reading) rather than a wall-clock unix stamp so freshness is measured
// monotonically — a backward wall-clock jump cannot extend authority past the TTL. The derived snapshot is
// trusted only within platformSharedDerivedTTL; a stale snapshot HARD-EXPIRES to fail closed.
var platformSharedDerivedAt atomic.Pointer[time.Time]

const platformSharedDerivedTTL = 15 * time.Minute

var chandlerBaseMu sync.RWMutex
var resolvedChandlerBaseURL string

func init() {
	servedClusters.Store(&sync.Map{})
	platformSharedConfig.Store(&sync.Map{})
	platformSharedDerived.Store(&sync.Map{})
}

// AddPlatformSharedCluster designates a cluster as an EXPLICITLY-configured platform-shared edge. This set is
// operator-declared and not revoked at runtime; canonical Quartermaster status flows through the separately-
// refreshed derived set instead (see LoadPlatformSharedClusters).
func AddPlatformSharedCluster(id string) {
	if strings.TrimSpace(id) == "" {
		return
	}
	platformSharedConfig.Load().Store(id, true)
}

// IsPlatformSharedCluster reports whether the cluster is a platform-shared edge per EITHER the explicit config
// or the canonical Quartermaster-derived snapshot.
func IsPlatformSharedCluster(id string) bool {
	if strings.TrimSpace(id) == "" {
		return false
	}
	if _, ok := platformSharedConfig.Load().Load(id); ok {
		return true
	}
	// The Quartermaster-derived snapshot is trusted only while fresh: a hard expiry means a prolonged QM
	// outage denies (fail closed) instead of authorizing on a stale set forever. Measured monotonically.
	if !platformSharedSnapshotFresh() {
		return false
	}
	_, ok := platformSharedDerived.Load().Load(id)
	return ok
}

// platformSharedSnapshotFresh reports whether the Quartermaster-derived set is
// recent enough for a cluster's absence from it to mean anything.
func platformSharedSnapshotFresh() bool {
	at := platformSharedDerivedAt.Load()
	return at != nil && time.Since(*at) <= platformSharedDerivedTTL
}

var quartermasterClient *qmclient.GRPCClient

var listTLSBundlesFn = func(ctx context.Context, clusterID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTLSBundlesResponse, error) {
	if quartermasterClient == nil {
		return nil, status.Error(codes.Unavailable, "quartermaster unavailable")
	}
	return quartermasterClient.ListTLSBundles(ctx, clusterID, pagination)
}

// servedClustersAPI is the narrow Quartermaster surface LoadServedClusters
// needs. The concrete *qmclient.GRPCClient satisfies it; tests supply a stub.
type servedClustersAPI interface {
	ListServiceClusterAssignments(ctx context.Context, instanceID, serviceType string) (*quartermasterpb.ListServiceClusterAssignmentsResponse, error)
}

// servedClustersClient is a synchronized holder for the Quartermaster client
// used by the periodic served-clusters refresh. The refresh goroutine and the
// reconnect goroutine (which re-sets the client) run concurrently, so this path
// reads/writes the client through an atomic pointer rather than the plain
// quartermasterClient global.
var servedClustersClient atomic.Pointer[qmclient.GRPCClient]

var navigatorClient *navclient.Client
var configSeedApplyAckWriter configSeedApplyAckRecorder
var serverCert serverCertHolder

var certRefreshRequests = make(chan struct{}, 1)

var publicCertAssignmentMu sync.Mutex

func requestCertRefresh() {
	select {
	case certRefreshRequests <- struct{}{}:
	default:
	}
}

var errStreamNotCurrent = errors.New("helmsman control stream is not current for node")
var errConfigSeedApplyAckDurabilityUnavailable = errors.New("ConfigSeed apply ACK durability unavailable")
var errConfigSeedApplyAckIdentityMissing = errors.New("ConfigSeed apply ACK requires a registered node and cluster")

// serverCertHolder stores the current server TLS certificate set, updated
// atomically by the CertRefreshLoop when Navigator-backed TLS material changes.
type serverCertHolder struct {
	certs atomic.Pointer[serverCertSet]
}

type serverCertSet struct {
	byName map[string]*tls.Certificate
}

type configSeedApplyAckRecorder interface {
	Enqueue(context.Context, string, string, *ipcpb.ConfigSeedApplyResult) error
}

func (h *serverCertHolder) StoreBundles(bundles []*ipcpb.TLSCertBundle) error {
	set := &serverCertSet{byName: map[string]*tls.Certificate{}}
	for _, bundle := range bundles {
		if bundle == nil || strings.TrimSpace(bundle.GetCertPem()) == "" || strings.TrimSpace(bundle.GetKeyPem()) == "" {
			continue
		}
		cert, err := tls.X509KeyPair([]byte(bundle.GetCertPem()), []byte(bundle.GetKeyPem()))
		if err != nil {
			return fmt.Errorf("parse TLS bundle %q: %w", bundle.GetBundleId(), err)
		}
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return fmt.Errorf("parse TLS leaf certificate %q: %w", bundle.GetBundleId(), err)
		}
		if now := time.Now(); now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
			return fmt.Errorf("TLS bundle %q certificate is outside its validity interval", bundle.GetBundleId())
		}
		cert.Leaf = leaf
		certPtr := &cert
		names := tlsBundleNames(bundle)
		for _, name := range names {
			if !certCoversBundleName(cert.Leaf, name) {
				return fmt.Errorf("TLS bundle %q certificate does not cover configured name %q", bundle.GetBundleId(), name)
			}
			set.byName[name] = certPtr
		}
	}
	if len(set.byName) == 0 {
		return fmt.Errorf("no usable TLS bundles")
	}
	h.certs.Store(set)
	return nil
}

func (h *serverCertHolder) Loaded() bool {
	return h.certs.Load() != nil
}

func (h *serverCertHolder) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	set := h.certs.Load()
	if set == nil || len(set.byName) == 0 {
		return nil, fmt.Errorf("no TLS certificate loaded")
	}
	serverName := ""
	if hello != nil {
		serverName = strings.Trim(strings.ToLower(hello.ServerName), ".")
	}
	if serverName != "" {
		if cert := set.byName[serverName]; cert != nil {
			return usableServerCertificate(cert)
		}
		for pattern, cert := range set.byName {
			if cert != nil && wildcardMatches(pattern, serverName) {
				return usableServerCertificate(cert)
			}
		}
	}
	return nil, fmt.Errorf("no public TLS certificate for SNI %q", serverName)
}

func usableServerCertificate(cert *tls.Certificate) (*tls.Certificate, error) {
	if cert == nil || cert.Leaf == nil || time.Now().Before(cert.Leaf.NotBefore) || !time.Now().Before(cert.Leaf.NotAfter) {
		return nil, fmt.Errorf("server TLS certificate is outside its validity interval")
	}
	return cert, nil
}

func tlsBundleNames(bundle *ipcpb.TLSCertBundle) []string {
	seen := map[string]struct{}{}
	out := []string{}
	add := func(value string) {
		value = strings.Trim(strings.ToLower(strings.TrimSpace(value)), ".")
		if value == "" {
			return
		}
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	for _, name := range strings.Split(bundle.GetDomain(), ",") {
		add(name)
	}
	for _, name := range bundle.GetSiteAddresses() {
		add(name)
	}
	return out
}

func certCoversBundleName(cert *x509.Certificate, name string) bool {
	if cert == nil {
		return false
	}
	name = strings.Trim(strings.ToLower(strings.TrimSpace(name)), ".")
	if name == "" {
		return true
	}
	if strings.HasPrefix(name, "*.") {
		for _, dnsName := range cert.DNSNames {
			if strings.Trim(strings.ToLower(strings.TrimSpace(dnsName)), ".") == name {
				return true
			}
		}
		return cert.VerifyHostname("foghorn."+strings.TrimPrefix(name, "*.")) == nil
	}
	return cert.VerifyHostname(name) == nil
}

func wildcardMatches(pattern, serverName string) bool {
	pattern = strings.Trim(strings.ToLower(strings.TrimSpace(pattern)), ".")
	serverName = strings.Trim(strings.ToLower(strings.TrimSpace(serverName)), ".")
	if !strings.HasPrefix(pattern, "*.") || serverName == "" {
		return false
	}
	suffix := strings.TrimPrefix(pattern, "*.")
	if !strings.HasSuffix(serverName, "."+suffix) {
		return false
	}
	prefix := strings.TrimSuffix(serverName, "."+suffix)
	return prefix != "" && !strings.Contains(prefix, ".")
}

// validateBootstrapTokenFn allows tests to override token validation.
// In production this calls quartermasterClient.ValidateBootstrapToken.
var validateBootstrapTokenFn func(ctx context.Context, token string) (*quartermasterpb.ValidateBootstrapTokenResponse, error)
var getNodeOwnerFn func(ctx context.Context, nodeID string) (*quartermasterpb.NodeOwnerResponse, error)
var getClusterFn func(ctx context.Context, clusterID string) (*quartermasterpb.InfrastructureCluster, error)

// registerThumbnailServingCellFn is the register-before-mint call to Commodore; overridable in tests. In production it
// dials the live CommodoreClient. Returns registered=false with an error when no client is wired.
var registerThumbnailServingCellFn = func(ctx context.Context, streamID, tenantID, clusterID string) (bool, error) {
	if CommodoreClient == nil {
		return false, errNoCommodoreForThumbnailRegister
	}
	return CommodoreClient.RegisterStreamThumbnailServingCell(ctx, streamID, tenantID, clusterID)
}

var errNoCommodoreForThumbnailRegister = errors.New("no commodore client to register the thumbnail serving cell")

// thumbnailRegistrationCacheTTL bounds how often a live stream's serving cell is re-registered. Live thumbnails refresh
// every few seconds, but the ownership fact (this stream's thumbnails are served by THIS cell) is stable, so
// registering once and caching the positive result collapses a per-refresh cross-service write into at most one write
// per interval. This is a WRITE-AMPLIFICATION optimization ONLY — it is NOT a deletion-safety mechanism, and its value
// is not a safety ceiling. Deletion safety is enforced per attempt by ClaimThumbnailAttempt's tombstone fence
// (thumbnail_publication.go): once a stream is deleted a durable cleanup tombstone exists, and NO further presigned
// upload authority is issued, regardless of whether the ownership registration is still cached. A presigned PUT from an
// attempt that CLAIMED before the tombstone can still land up to thumbnailUploadTTL later; those stragglers are
// reclaimed by the deletion's delayed sweep and are bounded by the upload TTL, not by this cache TTL.
const thumbnailRegistrationCacheTTL = 2 * time.Minute

// thumbnailRegistrationCache memoizes a SUCCESSFUL serving-cell registration per live stream (key = stream id; the cell
// is always this Foghorn's localClusterID). Refusals/errors are NOT cached — they are re-checked on the next mint.
var thumbnailRegistrationCache = cache.New(cache.Options{
	TTL:        thumbnailRegistrationCacheTTL,
	MaxEntries: 200000,
}, cache.MetricsHooks{})

// liveThumbnailMintMayProceed is the register-before-mint fence: a live thumbnail may be minted ONLY once this cell is
// durably registered as a serving cell (so a later deletion can reach the bytes). Returns false — dropping the upload —
// when registration errors (no client / transport) OR is refused (registered=false: the stream was deleted, deletion
// won the serialize race, no object must be created). A prior success is cached for thumbnailRegistrationCacheTTL, so a
// steady stream registers at most once per interval rather than on every refresh.
func liveThumbnailMintMayProceed(streamID, tenantID, clusterID string, logger logging.Logger) bool {
	v, ok, err := thumbnailRegistrationCache.Get(context.Background(), streamID, func(loadCtx context.Context, _ string) (interface{}, bool, error) {
		regCtx, regCancel := context.WithTimeout(loadCtx, thumbnailMintTimeout)
		defer regCancel()
		registered, rErr := registerThumbnailServingCellFn(regCtx, streamID, tenantID, clusterID)
		if rErr != nil {
			return false, false, rErr // do not cache transport/no-client errors
		}
		if !registered {
			return false, false, nil // do not cache a refusal (deleted stream) — re-check on the next mint
		}
		return true, true, nil // cache the permanent ownership fact for the TTL
	})
	if err != nil {
		logger.WithError(err).WithFields(logging.Fields{"thumbnail_key": streamID, "tenant_id": tenantID}).
			Warn("Failed to register live thumbnail serving cell; dropping (mint fenced on durable ownership)")
		return false
	}
	if !ok {
		logger.WithFields(logging.Fields{"thumbnail_key": streamID, "tenant_id": tenantID}).
			Info("Live thumbnail serving-cell registration refused (stream deleted); dropping upload")
		return false
	}
	registered, isBool := v.(bool)
	return isBool && registered
}

var geoipCache *cache.Cache

// GetStreamSource returns the source node and base URL for a given internal_name if known
func GetStreamSource(internalName string) (nodeID string, baseURL string, ok bool) {
	return getStreamSource(internalName, func(string) bool { return true })
}

// GetStreamSourceForTenant is GetStreamSource restricted to nodes whose
// authenticated cluster may run the tenant's media. Every node reports the
// streams it holds by bare internal name, so any node, including one in another
// tenant's self-hosted cluster, can claim to hold an input for a stream it
// names; only a node the tenant's media may run on is a source for it.
func GetStreamSourceForTenant(tenantID, internalName string) (nodeID string, baseURL string, ok bool) {
	return getStreamSource(internalName, func(nodeID string) bool { return nodeMayRunTenant(nodeID, tenantID) })
}

func nodeMayRunTenant(nodeID, tenantID string) bool {
	ns := state.DefaultManager().GetNodeState(nodeID)
	return ns != nil && ClusterAccessibleForTenant(ns.ClusterID, tenantID)
}

func getStreamSource(internalName string, eligible func(nodeID string) bool) (nodeID string, baseURL string, ok bool) {
	// Prefer a node that reports inputs and is not replicated.
	instances := state.DefaultManager().GetStreamInstances(internalName)
	var bestID string
	var bestAt time.Time
	for id, inst := range instances {
		if inst.Inputs > 0 && !inst.Replicated && inst.Status != "offline" && eligible(id) {
			if bestID == "" || inst.LastUpdate.After(bestAt) {
				bestID = id
				bestAt = inst.LastUpdate
			}
		}
	}
	if bestID != "" {
		if ns := state.DefaultManager().GetNodeState(bestID); ns != nil {
			return bestID, ns.BaseURL, true
		}
		return bestID, "", true
	}

	// Fallback: early-start flows can see STREAM_BUFFER before node stats populate Inputs.
	// In that case, use the stream union state's NodeID.
	if st := state.DefaultManager().GetStreamState(internalName); st != nil && st.NodeID != "" && !instances[st.NodeID].Replicated && instances[st.NodeID].Status != "offline" && eligible(st.NodeID) {
		if ns := state.DefaultManager().GetNodeState(st.NodeID); ns != nil {
			return st.NodeID, ns.BaseURL, true
		}
		return st.NodeID, "", true
	}
	if nodeID, baseURL, ok := getStreamSourceFromLifecycleDB(internalName, eligible); ok {
		return nodeID, baseURL, true
	}

	return "", "", false
}

func getStreamSourceFromLifecycleDB(internalName string, eligible func(nodeID string) bool) (nodeID string, baseURL string, ok bool) {
	for _, report := range recentLifecycleStreamReports(internalName) {
		if report.stream.GetInputs() <= 0 || report.stream.GetReplicated() || !eligible(report.nodeID) {
			continue
		}
		return report.nodeID, report.baseURL, true
	}
	return "", "", false
}

type lifecycleStreamReport struct {
	nodeID  string
	baseURL string
	stream  *ipcpb.StreamData
}

// recentLifecycleStreamReports returns the stream as each node's persisted
// lifecycle snapshot of the last two minutes lists it, newest first.
func recentLifecycleStreamReports(internalName string) []lifecycleStreamReport {
	if db == nil || internalName == "" {
		return nil
	}
	rows, err := foghorndb.New(db).ListRecentNodeLifecycles(context.Background())
	if err != nil {
		return nil
	}
	var reports []lifecycleStreamReport
	for _, row := range rows {
		var update ipcpb.NodeLifecycleUpdate
		if err := json.Unmarshal([]byte(row.Lifecycle), &update); err != nil {
			continue
		}
		if stream := update.GetStreams()[internalName]; stream != nil {
			reports = append(reports, lifecycleStreamReport{nodeID: row.NodeID, baseURL: update.GetBaseUrl(), stream: stream})
		}
	}
	return reports
}

// DescribeStreamSourceCandidates lists every node that reports the stream, in
// shared state or in a recent lifecycle snapshot, with the facts
// GetStreamSourceForTenant decides on. A DVR start that finds no source logs
// it: its caller only sees a sanitized Unavailable.
func DescribeStreamSourceCandidates(tenantID, internalName string) []string {
	sm := state.DefaultManager()
	instances := sm.GetStreamInstances(internalName)
	nodeIDs := slices.Sorted(maps.Keys(instances))
	out := make([]string, 0, len(nodeIDs)+2)
	for _, nodeID := range nodeIDs {
		inst := instances[nodeID]
		out = append(out, fmt.Sprintf("state %s inputs=%d replicated=%t status=%s runtime=%s entitlement=%s",
			nodeID, inst.Inputs, inst.Replicated, inst.Status, inst.RuntimeName, sourceEntitlement(nodeID, tenantID)))
	}
	if st := sm.GetStreamState(internalName); st != nil && st.NodeID != "" {
		if _, listed := instances[st.NodeID]; !listed {
			out = append(out, fmt.Sprintf("union %s status=%s entitlement=%s", st.NodeID, st.Status, sourceEntitlement(st.NodeID, tenantID)))
		}
	}
	for _, report := range recentLifecycleStreamReports(internalName) {
		out = append(out, fmt.Sprintf("lifecycle %s inputs=%d replicated=%t entitlement=%s",
			report.nodeID, report.stream.GetInputs(), report.stream.GetReplicated(), sourceEntitlement(report.nodeID, tenantID)))
	}
	return out
}

// NodeOutputs tracks the MistServer output configurations for each node
type NodeOutputs struct {
	NodeID      string
	BaseURL     string
	OutputsJSON string         // Raw outputs JSON from MistServer
	Outputs     map[string]any // Parsed outputs map
	// PlaybackFormats is the node's playback format catalog.
	PlaybackFormats mist.PlaybackFormatCatalog
	LastUpdate      time.Time
}

// artifactDeletedHandler retires a node's placement after the node reports it removed the artifact's
// bytes; both the ArtifactDeleted and the DVRStopped{deleted} reports go through it.
var artifactDeletedHandler = handleNodeArtifactDeleted

// Optional analytics callbacks set by handlers package
var artifactMapUpdatedHandler func(nodeID string)
var catalogDirtyHandler func()
var terminalPushTargetActivationHandler func(nodeID string, result *ipcpb.ActivatePushTargetsResult) error
var pushTargetActivationResultHandler func(nodeID string, result *ipcpb.ActivatePushTargetsResult) error
var pushTargetDeactivationHandler func(nodeID string, result *ipcpb.DeactivatePushTargetsResult) error

// SetTerminalPushTargetActivationHandler registers the durable status and
// capacity cleanup that must complete before a non-retryable target revision
// can be acknowledged.
func SetTerminalPushTargetActivationHandler(handler func(nodeID string, result *ipcpb.ActivatePushTargetsResult) error) {
	terminalPushTargetActivationHandler = handler
}

func SetPushTargetActivationResultHandler(handler func(nodeID string, result *ipcpb.ActivatePushTargetsResult) error) {
	pushTargetActivationResultHandler = handler
}

// SetPushTargetDeactivationHandler registers the durable status, tracking, and
// capacity cleanup that must precede settlement of an offline obligation.
func SetPushTargetDeactivationHandler(handler func(nodeID string, result *ipcpb.DeactivatePushTargetsResult) error) {
	pushTargetDeactivationHandler = handler
}

// SetOnArtifactMapUpdated registers a callback invoked when Helmsman reports a real artifact-map change.
func SetOnArtifactMapUpdated(handler func(nodeID string)) {
	artifactMapUpdatedHandler = handler
}

// NotifyArtifactMapUpdated notifies the registered callback about an artifact-map change.
func NotifyArtifactMapUpdated(nodeID string) {
	if artifactMapUpdatedHandler == nil || strings.TrimSpace(nodeID) == "" {
		return
	}
	artifactMapUpdatedHandler(nodeID)
}

// SetOnCatalogDirty registers a callback invoked when an authoritative artifact lifecycle
// mutation commits and the durable Commodore catalog projection needs a refresh.
func SetOnCatalogDirty(handler func()) {
	catalogDirtyHandler = handler
}

// NotifyCatalogDirty kicks the artifact reconciler (the sole catalog writer) after a committed
// lifecycle mutation, so the durable catalog reflects the new sync/finalize/freeze state
// promptly instead of waiting for the slow fallback pass. This is a catalog-specific signal:
// unlike NotifyArtifactMapUpdated (a node cache-map change), it fires on lifecycle transitions
// even when no node-map delta occurred.
func NotifyCatalogDirty() {
	if catalogDirtyHandler == nil {
		return
	}
	catalogDirtyHandler()
}

// Init initializes the global registry
func Init(logger logging.Logger, cClient *commodore.GRPCClient, processor MistTriggerProcessor) {
	registry = &Registry{conns: make(map[string]*conn), log: logger}
	CommodoreClient = cClient
	mistTriggerProcessor = processor
}

// AliveNodeIDs returns IDs of nodes with a heartbeat within the given threshold.
// Used by the edge health sync to batch-report alive edges to Quartermaster.
func AliveNodeIDs(staleThreshold time.Duration) []string {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	cutoff := time.Now().Add(-staleThreshold)
	ids := make([]string, 0, len(registry.conns))
	for _, c := range registry.conns {
		if c.last.After(cutoff) {
			id := c.canonicalID
			if id == "" {
				continue
			}
			ids = append(ids, id)
		}
	}
	return ids
}

// CommandRelay forwards control commands to the Foghorn instance holding a node's stream.
type CommandRelay struct {
	store         *state.RedisStateStore
	instanceID    string
	advertiseAddr string
	pool          CommandRelayPool
	logger        logging.Logger
}

// CommandRelayPool is the subset of FoghornPool needed by the relay layer.
type CommandRelayPool interface {
	GetOrCreate(key, addr string) (CommandRelayClient, error)
}

// CommandRelayClient is the subset of foghorn.GRPCClient needed by the relay layer.
type CommandRelayClient interface {
	Relay() foghornrelaypb.FoghornRelayClient
}

var commandRelay *CommandRelay

// InitRelay sets up the HA command relay. Pass nil to disable (single-instance mode).
// advertiseAddr is the host:port that peer instances use to reach this instance's gRPC server.
func InitRelay(store *state.RedisStateStore, instanceID, advertiseAddr string, pool CommandRelayPool, logger logging.Logger) {
	if store == nil || pool == nil {
		commandRelay = nil
		return
	}
	commandRelay = &CommandRelay{
		store:         store,
		instanceID:    instanceID,
		advertiseAddr: advertiseAddr,
		pool:          pool,
		logger:        logger,
	}
}

// GetRedisStore returns the relay's RedisStateStore (used by lifecycle hooks).
// Returns nil if relay is not configured.
func GetRedisStore() *state.RedisStateStore {
	if commandRelay == nil {
		return nil
	}
	return commandRelay.store
}

// GetInstanceID returns the relay's instance ID.
func GetInstanceID() string {
	if commandRelay == nil {
		return ""
	}
	return commandRelay.instanceID
}

// GetAdvertiseAddr returns the relay's advertise address (host:port).
func GetAdvertiseAddr() string {
	if commandRelay == nil {
		return ""
	}
	return commandRelay.advertiseAddr
}

func (r *CommandRelay) forward(ctx context.Context, req *foghornrelaypb.ForwardCommandRequest) error {
	if r == nil || r.store == nil {
		return fmt.Errorf("relay: not configured")
	}
	commandType := RelayCommandType(req)
	confirmedStop := req.GetStopSessions() != nil || req.GetStopClaimedSessions() != nil
	requestID := RelayRequestID(req)
	log := r.logger.WithFields(logging.Fields{
		"target_node_id":  req.GetTargetNodeId(),
		"target_instance": "",
		"command_type":    commandType,
		"request_id":      requestID,
	})
	incRelayForward(commandType, "attempt")

	owner, err := r.store.GetConnOwner(ctx, req.TargetNodeId)
	if err != nil {
		incRelayForward(commandType, "owner_lookup_error")
		return fmt.Errorf("relay: lookup owner for node %s: %w", req.TargetNodeId, err)
	}
	if owner.InstanceID == "" {
		incRelayForward(commandType, "owner_missing")
		return ErrNotConnected
	}
	log = log.WithField("target_instance", owner.InstanceID)
	if owner.InstanceID == r.instanceID {
		incRelayForward(commandType, "owner_is_self")
		return ErrNotConnected
	}
	if owner.GRPCAddr == "" {
		incRelayForward(commandType, "owner_missing_addr")
		return fmt.Errorf("relay: no address for instance %s", owner.InstanceID)
	}
	evictStale := func() {
		if _, derr := r.store.DeleteConnOwnerIfMatch(ctx, req.TargetNodeId, owner.InstanceID, owner.GRPCAddr, owner.Fence); derr != nil {
			log.WithError(derr).WithField("node_id", req.TargetNodeId).Debug("Failed to evict stale conn owner during relay")
		}
	}
	if r.pool == nil {
		incRelayForward(commandType, "pool_unavailable")
		return fmt.Errorf("relay: no client pool configured")
	}
	client, err := r.pool.GetOrCreate(owner.InstanceID, owner.GRPCAddr)
	if err != nil {
		if !confirmedStop {
			evictStale()
		}
		incRelayForward(commandType, "dial_error")
		return fmt.Errorf("relay: dial %s: %w", owner.GRPCAddr, err)
	}
	ctx = metadata.AppendToOutgoingContext(ctx,
		"x-foghorn-instance-id", r.instanceID,
		"x-relay-target-node-id", req.GetTargetNodeId(),
		"x-relay-command-type", commandType,
		"x-relay-request-id", requestID,
	)
	resp, err := client.Relay().ForwardCommand(ctx, req)
	if err != nil {
		if req.GetProcessingJob() != nil && status.Code(err) == codes.FailedPrecondition {
			incRelayForward(commandType, "peer_incompatible")
			return fmt.Errorf("relay: peer %s cannot accept processing: %w", owner.InstanceID, err)
		}
		// The peer holds the connection but cannot confirm it, so its ownership key stays.
		if req.GetConfigSeed() != nil && status.Code(err) == codes.FailedPrecondition {
			incRelayForward(commandType, "peer_unconfirmed")
			return fmt.Errorf("relay: peer %s cannot confirm ownership: %w", owner.InstanceID, err)
		}
		if status.Code(err) == codes.Unimplemented {
			return fmt.Errorf("relay: peer %s does not implement ForwardCommand: %w", owner.InstanceID, err)
		}
		if !confirmedStop {
			evictStale()
		}
		incRelayForward(commandType, "rpc_error")
		log.WithError(err).Warn("Relay forward RPC failed")
		return fmt.Errorf("relay: forward to %s: %w", owner.InstanceID, err)
	}
	if resp == nil {
		if !confirmedStop {
			evictStale()
		}
		return fmt.Errorf("relay: peer %s returned nil response", owner.InstanceID)
	}
	if confirmedStop {
		if resp.GetOwnerMissing() {
			evictStale()
			return ErrNotConnected
		}
		if !resp.GetDelivered() || !resp.GetStopEffectConfirmed() {
			incRelayForward(commandType, "effect_unconfirmed")
			return fmt.Errorf("relay: peer %s did not confirm session termination: %s", owner.InstanceID, resp.GetError())
		}
		incRelayForward(commandType, "delivered")
		return nil
	}
	if !resp.Delivered {
		evictStale()
		incRelayForward(commandType, "peer_rejected")
		log.WithField("peer_error", resp.Error).Warn("Relay forward rejected by peer")
		return fmt.Errorf("relay: peer %s rejected: %s", owner.InstanceID, resp.Error)
	}
	incRelayForward(commandType, "delivered")
	return nil
}

func relayFailure(localErr, relayErr error) error {
	if relayErr == nil {
		return nil
	}
	if localErr == nil {
		return relayErr
	}
	return fmt.Errorf("%w (relay failed: %w)", localErr, relayErr)
}

func RelayCommandType(req *foghornrelaypb.ForwardCommandRequest) string {
	switch req.GetCommand().(type) {
	case *foghornrelaypb.ForwardCommandRequest_ConfigSeed:
		return "config_seed"
	case *foghornrelaypb.ForwardCommandRequest_DvrStart:
		return "dvr_start"
	case *foghornrelaypb.ForwardCommandRequest_DvrStop:
		return "dvr_stop"
	case *foghornrelaypb.ForwardCommandRequest_ClipDelete:
		return "clip_delete"
	case *foghornrelaypb.ForwardCommandRequest_DvrDelete:
		return "dvr_delete"
	case *foghornrelaypb.ForwardCommandRequest_VodDelete:
		return "vod_delete"
	case *foghornrelaypb.ForwardCommandRequest_DtshSync:
		return "dtsh_sync"
	case *foghornrelaypb.ForwardCommandRequest_StopSessions:
		return "stop_sessions"
	case *foghornrelaypb.ForwardCommandRequest_StopClaimedSessions:
		return "stop_claimed_sessions"
	case *foghornrelaypb.ForwardCommandRequest_InvalidateSessions:
		return "invalidate_sessions"
	case *foghornrelaypb.ForwardCommandRequest_DeactivatePushTargets:
		return "deactivate_push_targets"
	case *foghornrelaypb.ForwardCommandRequest_ProcessingJob:
		return "processing_job"
	case *foghornrelaypb.ForwardCommandRequest_Freeze:
		return "freeze"
	case *foghornrelaypb.ForwardCommandRequest_ProcessingMemoryReservation:
		return "processing_memory_reservation"
	case *foghornrelaypb.ForwardCommandRequest_DesiredStateUpdate:
		return "desired_state_update"
	case *foghornrelaypb.ForwardCommandRequest_ApplyManagedStream:
		return "apply_managed_stream"
	case *foghornrelaypb.ForwardCommandRequest_RetractManagedStream:
		return "retract_managed_stream"
	case *foghornrelaypb.ForwardCommandRequest_ReclaimDvrSegment:
		return "reclaim_dvr_segment"
	case *foghornrelaypb.ForwardCommandRequest_DvrRepairList:
		return "dvr_repair_list"
	default:
		return "unknown"
	}
}

func RelayRequestID(req *foghornrelaypb.ForwardCommandRequest) string {
	switch cmd := req.GetCommand().(type) {
	case *foghornrelaypb.ForwardCommandRequest_StopClaimedSessions:
		return cmd.StopClaimedSessions.GetRequestId()
	case *foghornrelaypb.ForwardCommandRequest_DvrStart:
		return cmd.DvrStart.GetRequestId()
	case *foghornrelaypb.ForwardCommandRequest_DvrStop:
		return cmd.DvrStop.GetRequestId()
	case *foghornrelaypb.ForwardCommandRequest_ClipDelete:
		return cmd.ClipDelete.GetRequestId()
	case *foghornrelaypb.ForwardCommandRequest_DvrDelete:
		return cmd.DvrDelete.GetRequestId()
	case *foghornrelaypb.ForwardCommandRequest_VodDelete:
		return cmd.VodDelete.GetRequestId()
	case *foghornrelaypb.ForwardCommandRequest_DtshSync:
		return cmd.DtshSync.GetRequestId()
	case *foghornrelaypb.ForwardCommandRequest_ProcessingJob:
		return cmd.ProcessingJob.GetJobId()
	case *foghornrelaypb.ForwardCommandRequest_Freeze:
		return cmd.Freeze.GetRequestId()
	case *foghornrelaypb.ForwardCommandRequest_ReclaimDvrSegment:
		return cmd.ReclaimDvrSegment.GetRequestId()
	case *foghornrelaypb.ForwardCommandRequest_DvrRepairList:
		return cmd.DvrRepairList.GetRequestId()
	default:
		return ""
	}
}

// SetDB sets the foreground pool for control-plane repositories and lifecycle ledgers.
func SetDB(database *sql.DB) {
	db = database
}

// GetDB returns the package-level DB for cross-package queries.
func GetDB() *sql.DB {
	return db
}

var bgDB *sql.DB

// SetBackgroundDB sets the pool that periodic recovery and inventory work uses,
// kept apart from SetDB's pool so that work cannot take the connections
// publisher admission, playback, and node control need.
func SetBackgroundDB(database *sql.DB) {
	bgDB = database
}

var livePool *sql.DB

// SetLiveDB sets the pool that database work of live streams outside the request paths uses, so periodic jobs
// cannot take its connections.
func SetLiveDB(database *sql.DB) {
	livePool = database
}

// liveDB returns the live pool, or backgroundDB's pool when no live pool is set.
func liveDB() *sql.DB {
	if livePool != nil {
		return livePool
	}
	return backgroundDB()
}

var invDB *sql.DB

// SetInventoryDB sets the pool node inventory persistence uses, so its presence refresh never waits
// behind background jobs or request paths.
func SetInventoryDB(database *sql.DB) {
	invDB = database
}

// inventoryDB returns the inventory pool, or backgroundDB's pool when no inventory pool is set.
func inventoryDB() *sql.DB {
	if invDB != nil {
		return invDB
	}
	return backgroundDB()
}

// backgroundDB returns the background pool, or SetDB's pool when no
// background pool is set.
func backgroundDB() *sql.DB {
	if bgDB != nil {
		return bgDB
	}
	return db
}

// controlLogger returns the package-level logger, falling back to a fresh
// service logger if the registry has not been initialized yet.
func controlLogger() logging.Logger {
	if registry != nil && registry.log != nil {
		return registry.log
	}
	return logging.NewLoggerWithService("foghorn")
}

// SetLocalClusterID sets the primary cluster ID and marks it as served. It does NOT mark it platform-shared:
// a local CLUSTER_ID can be a tenant-dedicated/BYOC cluster, and inferring platform-shared authority from it
// would let a tenantless node there serve every resolved tenant's media. Platform-shared status comes ONLY from the canonical
// is_platform_official fact (LoadPlatformSharedClusters) or explicit validated config — see nodeMayServeTenant.
func SetLocalClusterID(id string) {
	localClusterID = id
	if strings.TrimSpace(localControlCellID) == "" {
		localControlCellID = id
	}
	servedClusters.Load().Store(id, true)
	clearResolvedChandlerBaseURL()
}

// SetLocalControlCellID records the failure-isolation cell independently of
// the virtual clusters served by authenticated node sessions.
func SetLocalControlCellID(id string) {
	localControlCellID = strings.TrimSpace(id)
	if localControlCellID == "" {
		localControlCellID = strings.TrimSpace(localClusterID)
	}
}

// LoadPlatformSharedClusters refreshes the Quartermaster-DERIVED platform-shared snapshot from the canonical
// is_platform_official fact, fetched through the Quartermaster client with a bounded context. On success it
// ATOMICALLY REPLACES the derived set, so a cluster whose flag was revoked stops being authorized this cycle.
// On any error (client unset, RPC failure) it leaves the previous snapshot in place — a transient QM outage
// must not suddenly deny every platform edge. The explicit config set is untouched.
func LoadPlatformSharedClusters() {
	if quartermasterClient == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := quartermasterClient.ListOfficialClusters(ctx)
	if err != nil || resp == nil {
		return
	}
	applyPlatformSharedRefresh(resp.GetClusters())
}

// applyPlatformSharedRefresh filters to ACTIVE official clusters, atomically replaces the derived snapshot,
// and stamps the refresh time (starting the freshness window). Split out so the filter/replace/expiry logic
// is unit-testable without a live Quartermaster.
func applyPlatformSharedRefresh(clusters []*quartermasterpb.InfrastructureCluster) {
	fresh := &sync.Map{}
	for _, c := range clusters {
		// Defense in depth: only ACTIVE official clusters confer platform-shared authority.
		if !c.GetIsPlatformOfficial() || !c.GetIsActive() {
			continue
		}
		if id := strings.TrimSpace(c.GetClusterId()); id != "" {
			fresh.Store(id, true)
		}
	}
	platformSharedDerived.Store(fresh)
	now := time.Now()
	platformSharedDerivedAt.Store(&now)
	storeRelayOfficialClusters(clusters)
}

// GetLocalClusterID returns the primary cluster ID for this Foghorn instance.
func GetLocalClusterID() string {
	return localClusterID
}

// AddServedCluster registers an additional cluster served by this Foghorn.
func AddServedCluster(id string) {
	publicCertAssignmentMu.Lock()
	defer publicCertAssignmentMu.Unlock()
	if _, loaded := servedClusters.Load().LoadOrStore(id, true); !loaded {
		requestCertRefresh()
	}
}

func isServedCluster(id string) bool {
	if id == "" {
		return false
	}
	_, ok := servedClusters.Load().Load(id)
	return ok
}

// IsServedCluster reports whether this Foghorn instance serves cluster id.
func IsServedCluster(id string) bool {
	return isServedCluster(id)
}

// LoadServedClusters bulk-loads this instance's active cluster assignments from
// Quartermaster (the schema owner) and atomically swaps the served set. The
// client is read from the synchronized holder so this never races the reconnect
// goroutine. Fail-quiet: a nil client leaves the previous snapshot in place.
func LoadServedClusters() {
	if c := servedClustersClient.Load(); c != nil {
		loadServedClustersFrom(c)
	}
}

// loadServedClustersFrom performs the RPC fetch + snapshot swap against the
// given client. Fail-quiet: a missing instance ID, RPC error, or nil response
// leaves the previous snapshot in place. Takes the client as an argument so it
// is unit-testable with a stub.
func loadServedClustersFrom(client servedClustersAPI) {
	instanceID := appconfig.Current().InstanceID
	if instanceID == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.ListServiceClusterAssignments(ctx, instanceID, "foghorn")
	if err != nil || resp == nil {
		return
	}
	applyServedClustersRefresh(resp.GetClusterIds(), resp.GetReleasedClusterIds())
}

// releasedControlClusters holds the tenant-private clusters whose control
// moved from this Foghorn's cell to another cell. Their edges are released
// and refused here so they reconnect to the new control cell.
var releasedControlClusters atomic.Pointer[map[string]struct{}]

// applyServedClustersRefresh atomically replaces the served set from the given
// cluster IDs and the released set, then releases local Helmsman connections
// of released clusters. localClusterID is always served and never released.
// Split out so the filter/replace logic is unit-testable without a live
// Quartermaster.
func applyServedClustersRefresh(clusterIDs, releasedClusterIDs []string) {
	fresh := &sync.Map{}
	if localClusterID != "" {
		fresh.Store(localClusterID, true)
	}
	for _, clusterID := range clusterIDs {
		if clusterID != "" {
			fresh.Store(clusterID, true)
		}
	}
	publicCertAssignmentMu.Lock()
	servedClusters.Store(fresh)
	publicCertAssignmentMu.Unlock()
	requestCertRefresh()

	released := make(map[string]struct{}, len(releasedClusterIDs))
	for _, clusterID := range releasedClusterIDs {
		if clusterID == "" {
			continue
		}
		if _, served := fresh.Load(clusterID); served {
			continue
		}
		released[clusterID] = struct{}{}
	}
	releasedControlClusters.Store(&released)
	releaseControlConnsForClusters(released)
}

func isReleasedControlCluster(clusterID string) bool {
	released := releasedControlClusters.Load()
	if released == nil || clusterID == "" {
		return false
	}
	_, ok := (*released)[clusterID]
	return ok
}

// releaseControlConnsForClusters ends the local Helmsman control streams of
// released clusters. Helmsman redials the cluster's Foghorn address, which now
// resolves to the new control cell.
func releaseControlConnsForClusters(released map[string]struct{}) {
	if registry == nil || len(released) == 0 {
		return
	}
	registry.mu.RLock()
	toRelease := make([]*conn, 0)
	for _, c := range registry.conns {
		if _, ok := released[c.clusterID]; ok {
			toRelease = append(toRelease, c)
		}
	}
	registry.mu.RUnlock()
	for _, c := range toRelease {
		c.releaseControl()
	}
}

func (c *conn) releaseControl() {
	if c == nil || c.release == nil {
		return
	}
	c.releaseOnce.Do(func() { close(c.release) })
}

// ServedClustersSnapshot returns the current set of served cluster IDs (sorted).
func ServedClustersSnapshot() []string {
	var ids []string
	servedClusters.Load().Range(func(key, _ any) bool {
		if s, ok := key.(string); ok {
			ids = append(ids, s)
		}
		return true
	})
	sort.Strings(ids)
	return ids
}

// StartServedClustersRefresh reloads authoritative assignments periodically and
// when a peer discovers a new node cluster. Refreshes stay outside media
// requests; an authenticated node's identity alone never grants an assignment.
func StartServedClustersRefresh(ctx context.Context, interval time.Duration, log logging.Logger) {
	requests := make(chan struct{}, 1)
	hints := servedClusterRefreshHints{last: make(map[string]time.Time)}
	manager := state.DefaultManager()
	manager.SetNodeClusterObserver(func(clusterID string) {
		if clusterID == "" || isServedCluster(clusterID) || isReleasedControlCluster(clusterID) {
			return
		}
		hints.request(clusterID, time.Now(), requests)
	})
	defer manager.SetNodeClusterObserver(nil)
	// Cover node changes between the startup snapshot and observer registration.
	LoadServedClusters()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-requests:
			LoadServedClusters()
		case <-ticker.C:
			LoadServedClusters()
			LoadPlatformSharedClusters()
			log.WithField("clusters", ServedClustersSnapshot()).Debug("Refreshed served + platform-shared clusters from Quartermaster")
		}
	}
}

const servedClusterHintMinInterval = 30 * time.Second

// enrollmentServedRefreshMinInterval bounds the assignment reads that
// enrollment refusals trigger, whatever the number of edges retrying.
const enrollmentServedRefreshMinInterval = 5 * time.Second

var enrollmentServedRefresh struct {
	mu   sync.Mutex
	last time.Time
}

// enrollmentClusterNotServed reports Quartermaster's refusal of a valid token
// whose cluster is missing from the request's served set.
func enrollmentClusterNotServed(err error) bool {
	st, ok := status.FromError(err)
	return ok && st.Code() == codes.PermissionDenied && strings.Contains(st.Message(), "not served by this instance")
}

// refreshServedClustersForEnrollment re-reads this instance's assignments
// unless an enrollment refusal already did within the minimum interval.
// Concurrent callers wait for the read in progress and then see its result.
func refreshServedClustersForEnrollment(now time.Time) {
	enrollmentServedRefresh.mu.Lock()
	defer enrollmentServedRefresh.mu.Unlock()
	if !enrollmentServedRefresh.last.IsZero() && now.Sub(enrollmentServedRefresh.last) < enrollmentServedRefreshMinInterval {
		return
	}
	enrollmentServedRefresh.last = now
	LoadServedClusters()
}

// bootstrapEdgeNodeServed sends the bootstrap request built with this
// instance's served snapshot. Quartermaster commits a private cluster's Foghorn
// assignments in the transaction that creates its enrollment token, while the
// snapshot is reloaded on a timer, so the first edge of a new cluster can
// present its token before the snapshot lists the cluster. A refusal for that
// reason re-reads the assignments and, when the snapshot changed, retries once.
func bootstrapEdgeNodeServed(build func(servedClusterIDs []string) *quartermasterpb.BootstrapEdgeNodeRequest) (*quartermasterpb.BootstrapEdgeNodeResponse, error) {
	send := func(served []string) (*quartermasterpb.BootstrapEdgeNodeResponse, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return bootstrapEdgeNodeFn(ctx, build(served))
	}
	served := ServedClustersSnapshot()
	resp, err := send(served)
	if err == nil || !enrollmentClusterNotServed(err) {
		return resp, err
	}
	refreshServedClustersForEnrollment(time.Now())
	fresh := ServedClustersSnapshot()
	if slices.Equal(served, fresh) {
		return resp, err
	}
	return send(fresh)
}

type servedClusterRefreshHints struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// A failed discovery answer has the same cooldown as a successful one. Peer
// heartbeats are hints and cannot turn an unknown cluster into a poll loop.
func (h *servedClusterRefreshHints) request(clusterID string, now time.Time, requests chan<- struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if last, ok := h.last[clusterID]; ok && now.Sub(last) < servedClusterHintMinInterval {
		return
	}
	select {
	case requests <- struct{}{}:
		for id, last := range h.last {
			if now.Sub(last) >= servedClusterHintMinInterval {
				delete(h.last, id)
			}
		}
		h.last[clusterID] = now
	default:
	}
}

// SetClipHashResolver sets the resolver for clip hash lookups
func SetClipHashResolver(resolver func(string) (string, string, error)) {
	clipHashResolver = resolver
}

// SetQuartermasterClient sets the Quartermaster client for edge enrollment and lookups
// resolveNodeFingerprintFn is the seam the Connect handler uses to resolve a node's canonical identity + tenant
// from its fingerprint. Wired to the real Quartermaster client; overridable in tests so registration can reach
// the post-resolution ownership acquisition with an authenticated identity.
var (
	resolveNodeFingerprintFn func(ctx context.Context, req *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error)
	bootstrapEdgeNodeFn      func(ctx context.Context, req *quartermasterpb.BootstrapEdgeNodeRequest) (*quartermasterpb.BootstrapEdgeNodeResponse, error)
)

func SetQuartermasterClient(c *qmclient.GRPCClient) {
	quartermasterClient = c
	servedClustersClient.Store(c)
	if c != nil {
		resolveNodeFingerprintFn = c.ResolveNodeFingerprint
		bootstrapEdgeNodeFn = c.BootstrapEdgeNode
	} else {
		resolveNodeFingerprintFn = nil
		bootstrapEdgeNodeFn = nil
	}
	clearResolvedChandlerBaseURL()
}

func init() {
	getNodeOwnerFn = func(ctx context.Context, nodeID string) (*quartermasterpb.NodeOwnerResponse, error) {
		if quartermasterClient == nil {
			return nil, status.Error(codes.Unavailable, "quartermaster unavailable")
		}
		return quartermasterClient.GetNodeOwner(ctx, nodeID)
	}
	getClusterFn = func(ctx context.Context, clusterID string) (*quartermasterpb.InfrastructureCluster, error) {
		if quartermasterClient == nil {
			return nil, status.Error(codes.Unavailable, "quartermaster unavailable")
		}
		resp, err := quartermasterClient.GetCluster(ctx, clusterID)
		if err != nil {
			return nil, err
		}
		return resp.GetCluster(), nil
	}
}

func clearResolvedChandlerBaseURL() {
	chandlerBaseMu.Lock()
	resolvedChandlerBaseURL = ""
	chandlerBaseMu.Unlock()
}

func cachedChandlerBaseURL() string {
	chandlerBaseMu.RLock()
	defer chandlerBaseMu.RUnlock()
	return resolvedChandlerBaseURL
}

func cacheChandlerBaseURL(value string) {
	chandlerBaseMu.Lock()
	resolvedChandlerBaseURL = value
	chandlerBaseMu.Unlock()
}

func resolvePlatformChandlerBaseURL() string {
	clusterID := strings.TrimSpace(localClusterID)
	if clusterID == "" || getClusterFn == nil {
		return ""
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	cluster, err := getClusterFn(ctx, clusterID)
	if err != nil || cluster == nil {
		return ""
	}

	baseDomain := pkgdns.NormalizeDomainScope(cluster.GetBaseUrl())
	if baseDomain == "" {
		return ""
	}

	clusterSlug := pkgdns.ClusterSlug(clusterID, cluster.GetClusterName())
	if clusterSlug == "" {
		return ""
	}

	fqdn, ok := pkgdns.ServiceFQDN("chandler", clusterSlug+"."+baseDomain)
	if !ok || fqdn == "" {
		return ""
	}

	return "https://" + fqdn
}

func reconcileNodeCluster(ctx context.Context, canonicalNodeID, clusterID string, logger logging.Logger) string {
	if canonicalNodeID == "" || getNodeOwnerFn == nil {
		return clusterID
	}

	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	ownerResp, err := getNodeOwnerFn(lookupCtx, canonicalNodeID)
	if err != nil {
		logger.WithError(err).WithField("node_id", canonicalNodeID).Debug("Node cluster reconciliation lookup failed")
		return clusterID
	}

	if ownerResp.GetClusterId() != "" && ownerResp.GetClusterId() != clusterID {
		logger.WithFields(logging.Fields{
			"node_id":           canonicalNodeID,
			"cluster_id_before": clusterID,
			"cluster_id_after":  ownerResp.GetClusterId(),
		}).Info("Reconciled node cluster from Quartermaster")
		return ownerResp.GetClusterId()
	}

	return clusterID
}

// SetNavigatorClient sets the Navigator client used for cluster TLS bundle retrieval.
func SetNavigatorClient(c *navclient.Client) { navigatorClient = c }

// SetConfigSeedApplyAckWriter installs Foghorn's local durable boundary for
// Helmsman apply results. Navigator delivery happens from the outbox worker.
func SetConfigSeedApplyAckWriter(w configSeedApplyAckRecorder) { configSeedApplyAckWriter = w }

func acceptConfigSeedApplyResult(ctx context.Context, writer configSeedApplyAckRecorder, session NodeSession, ack *ipcpb.ConfigSeedApplyResult) error {
	if writer == nil {
		return errConfigSeedApplyAckDurabilityUnavailable
	}
	if session.NodeID() == "" || strings.TrimSpace(session.ClusterID) == "" {
		return errConfigSeedApplyAckIdentityMissing
	}
	return writer.Enqueue(ctx, session.NodeID(), session.ClusterID, ack)
}

// SetGeoIPCache sets the GeoIP cache for cached lookup usage.
func SetGeoIPCache(c *cache.Cache) { geoipCache = c }

// SetGeoIPReader sets the GeoIP database used to locate nodes when composing
// config seeds. Nil leaves node location unset.
func SetGeoIPReader(r *geoip.Reader) { geoipReader = r }

// Server implements HelmsmanControl
type Server struct {
	ipcpb.UnimplementedHelmsmanControlServer
}

// connOwnerMessageRefreshInterval bounds how often a control message other than a heartbeat
// refreshes its node's conn_owner key.
var connOwnerMessageRefreshInterval = 15 * time.Second

func (s *Server) Connect(stream ipcpb.HelmsmanControl_ConnectServer) (err error) {
	// An instance that is draining has told its nodes to reconnect elsewhere.
	// Its listener is already closed, so this only catches a stream that was
	// being opened at that moment.
	if shuttingDown.Load() {
		return status.Error(codes.Unavailable, "foghorn is shutting down")
	}
	// Serialize Send across the goroutine-dispatched handlers below; gRPC
	// SendMsg is not concurrency-safe. Reassigning the parameter means every
	// downstream use (conn.stream storage, stream-identity comparisons, handler
	// dispatch) shares this one wrapper, so all sends funnel through its mutex.
	stream = &lockedStream{HelmsmanControl_ConnectServer: stream}
	updateConnectionID, err := announceControlCapabilities(stream)
	if err != nil {
		return err
	}
	var nodeID string
	// connFence is the ownership fence issued to THIS control connection at Register. It is captured
	// per-Connect-invocation, so a stale older connection's goroutine-dispatched handlers stamp the
	// lower fence and a reconnect (new Connect, higher fence) supersedes — the ordering key for
	// whole-node artifact reports across reconnects.
	var connFence int64
	// connProtocolVersion is the control-protocol version THIS connection declared at Register, captured
	// per-Connect-invocation. Freeze admission is bound to this captured value (passed into the handler),
	// NOT re-looked-up by node id later: a reconnect can replace the registry entry between a request's
	// receipt and its goroutine execution, so a re-lookup would admit an old session's request under a new
	// session's version. Binding to the capture keeps admission and the response stream on the same session.
	var connProtocolVersion int32
	// connSession is the IMMUTABLE authenticated identity of THIS connection, captured once at Register (after
	// identity resolution, when the conn is published) and passed BY VALUE into handlers. Handlers attribute work
	// to this captured session rather than re-reading the registry, so a reconnect that replaces the registry
	// entry between a message's receipt and its goroutine execution can never substitute a newer session for work
	// received on this connection.
	var connSession NodeSession
	// release belongs to the latest registration on this stream (see conn.release). Receiving runs in a
	// pump so the loop can end the stream when it closes.
	var release chan struct{}
	var registeredConn *conn
	supersededStream := false
	releasedToControlCell := false
	// registering has the log fields of a registration without an outcome yet.
	// Every return before "Helmsman registered" refuses it.
	var registering logging.Fields
	defer func() {
		if registering != nil {
			registry.log.WithFields(registering).WithField("code", status.Code(err).String()).Warn("Helmsman registration refused")
		}
	}()
	received := receiveControlMessages(stream)
	work := newControlWork(stream.Context(), func() string { return nodeID })
	// On initial message we expect a Register
	// keepConnOwnership refreshes, or restores after a lapse, this connection's conn_owner key for
	// its node (and its canonical id) under the connection's fence. A strictly higher fence that
	// took the node over makes this stream superseded: it is cleaned up and must close.
	var ownershipRefreshedAt time.Time
	keepConnOwnership := func(canonicalNodeID string) error {
		rs := GetRedisStore()
		if rs == nil {
			return nil
		}
		ownershipRefreshedAt = time.Now()
		refreshOrRestore := func(nid string) (lost bool) {
			err := rs.RefreshConnOwnerFenced(context.Background(), nid, GetInstanceID(), GetAdvertiseAddr(), connFence, state.ConnProtocol{ProtocolVersion: connProtocolVersion, ClusterID: connSession.ClusterID})
			switch {
			case err == nil:
				return false
			case errors.Is(err, state.ErrConnOwnerMissing):
				// Key expired (Redis blip / TTL lapse): re-acquire with our fence. If a strictly
				// higher fence beat us to it, we lost ownership and must close.
				acquired, aerr := rs.AcquireConnOwnerFenced(context.Background(), nid, GetInstanceID(), GetAdvertiseAddr(), connFence, state.ConnProtocol{ProtocolVersion: connProtocolVersion, ClusterID: connSession.ClusterID})
				if aerr != nil {
					registry.log.WithError(aerr).WithField("node_id", nid).Warn("Failed to restore conn owner in Redis")
					return false
				}
				return !acquired
			case errors.Is(err, state.ErrConnOwnerLost):
				return true
			default:
				registry.log.WithError(err).WithField("node_id", nid).Warn("Failed to refresh conn owner TTL")
				return false
			}
		}
		lost := refreshOrRestore(nodeID)
		if canonicalNodeID != nodeID {
			lost = refreshOrRestore(canonicalNodeID) || lost
		}
		if lost {
			registry.log.WithField("node_id", nodeID).Warn("Lost conn ownership to a higher-fence connection; closing superseded stream")
			cleanupControlDisconnect(nodeID, canonicalNodeID, stream, registry.log)
			return status.Error(codes.Aborted, "superseded by a newer control connection")
		}
		return nil
	}
receiveLoop:
	for {
		var msg *ipcpb.ControlMessage
		received.request()
		select {
		case next, ok := <-received.messages:
			if !ok || next.err != nil {
				break receiveLoop
			}
			msg = next.msg
		case <-release:
			supersededStream = registeredConn != nil && registeredConn.superseded.Load()
			releasedToControlCell = !supersededStream
			break receiveLoop
		}
		if nodeID != "" {
			if _, ok := currentControlConn(nodeID, stream); !ok {
				registry.log.WithField("node_id", nodeID).Warn("Closing stale Helmsman control stream")
				return nil
			}
		}
		// Pre-resolution non-dispatchability: every message except Register requires this connection's fully
		// resolved, published identity (connSession, captured once at Register after fingerprint/enrollment
		// resolution). A control message arriving before Register completes has no authenticated node to
		// attribute to or authorize against, so drop it rather than dispatch under an empty identity.
		if _, isRegister := msg.GetPayload().(*ipcpb.ControlMessage_Register); !isRegister && connSession.NodeID() == "" {
			registry.log.Warn("Dropping control message received before node identity resolution")
			continue
		}
		// Handlers outlive this iteration, and a later Register replaces the connection's identity, so
		// each message keeps the identity it arrived under.
		session, messageFence, protocolVersion := connSession, connFence, connProtocolVersion
		// Heartbeats keep this connection's ownership alive, but an edge whose heartbeats are late
		// still talks on the stream that owns it: any message from it keeps that ownership too, so
		// the lost-node pass never takes a connected edge for lost.
		switch msg.GetPayload().(type) {
		case *ipcpb.ControlMessage_Register, *ipcpb.ControlMessage_Heartbeat:
		default:
			if nodeID != "" && connFence > 0 && time.Since(ownershipRefreshedAt) >= connOwnerMessageRefreshInterval {
				canonicalNodeID := nodeID
				registry.mu.Lock()
				if c := registry.conns[nodeID]; c != nil && c.stream == stream && c.canonicalID != "" {
					canonicalNodeID = c.canonicalID
				}
				registry.mu.Unlock()
				if err := keepConnOwnership(canonicalNodeID); err != nil {
					return err
				}
			}
		}
		switch x := msg.GetPayload().(type) {
		case *ipcpb.ControlMessage_Register:
			nodeID = x.Register.GetNodeId()
			canonicalNodeID := nodeID
			if nodeID == "" {
				p, _ := peer.FromContext(stream.Context())
				registry.log.WithField("peer", func() string {
					if p != nil {
						return p.Addr.String()
					}
					return ""
				}()).Warn("Register without node_id")
				continue
			}
			var peerAddr string
			if p, _ := peer.FromContext(stream.Context()); p != nil {
				peerAddr = p.Addr.String()
			}
			registering = registrationLogFields(nodeID, peerAddr, x.Register)
			// HARD PROTOCOL CUT: reject any sidecar below the minimum at the EARLIEST point — before fence allocation,
			// fingerprint authentication, ownership acquisition, or registry publication — so a not-yet-upgraded (or
			// third-party) sidecar mutates NO state and simply fails closed with FailedPrecondition. There is no code
			// path that admits a below-minimum sidecar. This is also what makes inventory authority session-owned: past
			// here every admitted session is
			// inventory-authoritative, so the processor never trusts a payload field to decide.
			connProtocolVersion = x.Register.GetControlProtocolVersion()
			if connProtocolVersion < MinControlProtocolVersion {
				registry.log.WithFields(logging.Fields{
					"node_id":          nodeID,
					"protocol_version": connProtocolVersion,
					"minimum":          MinControlProtocolVersion,
				}).Warn("Rejecting control registration below the minimum protocol version; upgrade the edge sidecar")
				return status.Errorf(codes.FailedPrecondition, "control protocol version %d is below the minimum %d; upgrade the edge sidecar", connProtocolVersion, MinControlProtocolVersion)
			}
			if proofErr := nodeidentity.VerifyRegistration(x.Register, time.Now()); proofErr != nil {
				registry.log.WithError(proofErr).WithField("node_id", nodeID).Warn("Rejecting control registration without valid node proof")
				return status.Error(codes.Unauthenticated, "node identity proof is invalid")
			}
			registering["identity_proven"] = true
			if !exactNodeFingerprint(x.Register.GetFingerprint()) {
				registry.log.WithField("node_id", nodeID).Warn("Rejecting control registration with an invalid fingerprint format")
				return status.Error(codes.InvalidArgument, "node fingerprint digests must be lowercase SHA-256 hex")
			}

			cleanup := func() {
				cleanupControlDisconnect(nodeID, canonicalNodeID, stream, registry.log)
			}

			// SECURITY (identity-before-mutation): Redis conn ownership and the Ready=false artifact takeover
			// marker are acquired ONLY on the server-resolved CANONICAL id, and ONLY AFTER fingerprint/enrollment
			// resolution succeeds (below). Acquiring them here on the raw, self-asserted node_id would let a
			// connection that asserts an existing node's id — then fails enrollment — cordon that node's
			// artifacts and steal its ownership fence. Resolution mutates no ownership/readiness state; every
			// such mutation happens post-resolution, keyed on the authenticated identity.

			// Fingerprint-based tenant resolution (pre-provisioned mappings only; no creation here)
			tenantID := ""
			clusterID := ""
			host := ""
			var fingerprintResolutionErr error
			identityResolvedByControlPlane := false
			identityResolvedFromLocalAdmission := false
			durableFingerprintMatch := quartermasterpb.NodeFingerprintMatchSource_NODE_FINGERPRINT_MATCH_SOURCE_UNSPECIFIED
			durableAdmissionEligible := false
			{
				// Build resolver request
				host = controlPeerIP(peerAddr)

				// SECURITY: the node's IP is NOT written to state here — a registration that fails
				// fingerprint/enrollment below never authenticated, and writing its connection info on the raw,
				// self-asserted id would let it mutate a victim node's BinHost/liveness/routing/DNS. The write
				// happens only AFTER resolution succeeds, on the canonical id (see SetNodeConnectionInfo below).

				fpReq := &quartermasterpb.ResolveNodeFingerprintRequest{
					PeerIp:                       host,
					NodeIdentityPublicKeyEd25519: append([]byte(nil), x.Register.GetNodeIdentityPublicKeyEd25519()...),
				}
				if x.Register != nil && x.Register.Fingerprint != nil {
					fp := x.Register.Fingerprint
					fpReq.LocalIpv4 = append(fpReq.LocalIpv4, fp.GetLocalIpv4()...)
					fpReq.LocalIpv6 = append(fpReq.LocalIpv6, fp.GetLocalIpv6()...)
					if fp.GetMacsSha256() != "" {
						s := fp.GetMacsSha256()
						fpReq.MacsSha256 = &s
					}
					if fp.GetMachineIdSha256() != "" {
						s := fp.GetMachineIdSha256()
						fpReq.MachineIdSha256 = &s
					}
				}
				if resolveNodeFingerprintFn != nil {
					release, acquired := acquireNodeAdmissionControlPlaneSlot()
					var resp *quartermasterpb.ResolveNodeFingerprintResponse
					var err error
					if !acquired {
						incNodeAdmissionEvent("preauth", "saturated")
						err = status.Error(codes.ResourceExhausted, "node identity authority concurrency limit reached")
						// Full slots are no outage, so a saved admission may not replace
						// the authority's answer. Helmsman connects again.
						if !nodeIdentityAuthority.down(time.Now()) {
							cleanup()
							return err
						}
					} else {
						ctx, cancel := context.WithTimeout(context.Background(), nodeIdentityLookupTimeout)
						resp, err = resolveNodeFingerprintFn(ctx, fpReq)
						cancel()
						nodeIdentityAuthority.record(err, time.Now())
						release()
					}
					if err == nil && resp != nil && bytes.Equal(resp.GetNodeIdentityPublicKeyEd25519(), x.Register.GetNodeIdentityPublicKeyEd25519()) {
						tenantID = resp.TenantId
						if resp.CanonicalNodeId != "" {
							canonicalNodeID = resp.CanonicalNodeId
						}
						identityResolvedByControlPlane = tenantID != ""
						durableFingerprintMatch = resp.GetMatchSource()
						durableAdmissionEligible = durableFingerprintMatch == quartermasterpb.NodeFingerprintMatchSource_NODE_FINGERPRINT_MATCH_SOURCE_MACHINE_ID ||
							durableFingerprintMatch == quartermasterpb.NodeFingerprintMatchSource_NODE_FINGERPRINT_MATCH_SOURCE_MACS
						registry.log.WithFields(logging.Fields{"node_id": canonicalNodeID, "tenant_id": tenantID}).Info("Resolved tenant via fingerprint")
					} else if err == nil && resp != nil {
						fingerprintResolutionErr = status.Error(codes.PermissionDenied, nodeIdentityKeyMismatch)
						registry.log.WithField("node_id", nodeID).Warn("Fingerprint resolved to a different enrolled node key")
					} else if err != nil {
						fingerprintResolutionErr = err
						registry.log.WithError(err).WithField("node_id", nodeID).Debug("Fingerprint resolution did not match; enrollment token may be required")
					}
				}
			}

			fingerprintResolved := tenantID != ""
			tok := strings.TrimSpace(x.Register.GetEnrollmentToken())
			if !fingerprintResolved && nodeIdentityAuthorityRejected(fingerprintResolutionErr) {
				revokeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				revokeErr := revokeDurableNodeAdmission(revokeCtx, x.Register)
				cancel()
				if revokeErr != nil {
					incNodeAdmissionEvent("revoke", "failure")
					registry.log.WithError(revokeErr).WithField("node_id", nodeID).Warn("Could not remove authoritatively rejected local node admission")
				} else {
					incNodeAdmissionEvent("revoke", "success")
				}
				if nodeIdentityRefusalEndsStreams(fingerprintResolutionErr) {
					endCtx, endCancel := context.WithTimeout(context.Background(), 2*time.Second)
					endErr := endRefusedIdentity(endCtx, nodeIdentityDigest(x.Register.GetNodeIdentityPublicKeyEd25519()))
					endCancel()
					if endErr != nil {
						registry.log.WithError(endErr).Warn("Could not tell other replicas about a refused node identity")
					}
				}
				if nodeIdentityRefusalIsFinal(fingerprintResolutionErr) {
					registry.log.WithError(fingerprintResolutionErr).WithField("node_id", nodeID).Warn("Refusing control registration denied by the control plane")
					cleanup()
					return status.Error(codes.PermissionDenied, "node registration was refused")
				}
			}
			if shouldAttemptDurableNodeAdmission(fingerprintResolved, fingerprintResolutionErr, resolveNodeFingerprintFn != nil, tok) {
				lookupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				admission, admissionErr := loadDurableNodeAdmission(lookupCtx, x.Register)
				if admissionErr == nil {
					admissionErr = refuseInactiveTenantAdmission(lookupCtx, admission.tenantID)
				}
				cancel()
				if admissionErr == nil {
					incNodeAdmissionEvent("load", "success")
					canonicalNodeID = admission.canonicalNodeID
					tenantID = admission.tenantID
					clusterID = admission.clusterID
					fingerprintResolved = true
					identityResolvedFromLocalAdmission = true
					registry.log.WithFields(logging.Fields{
						"node_id": canonicalNodeID, "tenant_id": tenantID, "cluster_id": clusterID,
					}).Info("Recovered previously authenticated node admission from the local media cell")
				} else {
					incNodeAdmissionEvent("load", "failure")
					registry.log.WithError(admissionErr).WithField("node_id", nodeID).Debug("No usable local node admission during identity-authority outage")
				}
			}

			if !fingerprintResolved && tok == "" {
				registry.log.WithField("node_id", nodeID).Error("New edge node missing enrollment token")
				_ = sendControlError(stream, "ENROLLMENT_REQUIRED", "new edge nodes must provide an enrollment token")
				cleanup()
				return nil
			}

			if fingerprintResolved {
				if tok != "" {
					registry.log.WithField("node_id", nodeID).Debug("Ignoring enrollment token for already-registered node")
				}
			} else if tok != "" {
				if bootstrapEdgeNodeFn == nil {
					registry.log.WithField("node_id", nodeID).Error("Quartermaster client unavailable for enrollment")
					_ = sendControlError(stream, "ENROLLMENT_UNAVAILABLE", "enrollment service temporarily unavailable")
					cleanup()
					return nil
				}
				release, acquired := acquireNodeAdmissionControlPlaneSlot()
				if !acquired {
					incNodeAdmissionEvent("preauth", "saturated")
					if sendErr := sendControlError(stream, "ENROLLMENT_UNAVAILABLE", "enrollment service is busy; retry safely"); sendErr != nil {
						registry.log.WithError(sendErr).WithField("node_id", nodeID).Debug("Could not report enrollment saturation")
					}
					cleanup()
					return status.Error(codes.ResourceExhausted, "node enrollment concurrency limit reached")
				}
				resp, err := bootstrapEdgeNodeServed(func(servedClusterIDs []string) *quartermasterpb.BootstrapEdgeNodeRequest {
					return buildBootstrapEdgeNodeRequest(stream.Context(), x.Register, nodeID, peerAddr, tok, localClusterID, servedClusterIDs)
				})
				release()
				if err != nil {
					if enrollmentRotationRequired(err) {
						registry.log.WithError(err).WithField("node_id", nodeID).Warn("Edge enrollment requires explicit identity rotation")
						if sendErr := sendControlError(stream, "IDENTITY_ROTATION_REQUIRED", "enrollment token accepted; set EDGE_ENROLLMENT_TOKEN and HELMSMAN_ROTATE_NODE_IDENTITY=true together, then retry"); sendErr != nil {
							registry.log.WithError(sendErr).WithField("node_id", nodeID).Warn("Failed to send identity rotation requirement")
						}
					} else if categorizeEnrollmentError(err) {
						registry.log.WithError(err).WithField("node_id", nodeID).Error("Edge enrollment failed: invalid token")
						_ = sendControlError(stream, "ENROLLMENT_FAILED", "enrollment token invalid or expired")
					} else {
						registry.log.WithError(err).WithField("node_id", nodeID).Error("Edge enrollment unavailable")
						_ = sendControlError(stream, "ENROLLMENT_UNAVAILABLE", "enrollment service temporarily unavailable")
					}
					cleanup()
					return nil
				}
				if resp == nil {
					registry.log.WithField("node_id", nodeID).Error("Edge enrollment returned empty response")
					_ = sendControlError(stream, "ENROLLMENT_UNAVAILABLE", "enrollment service temporarily unavailable")
					cleanup()
					return nil
				}
				if resp.NodeId != "" {
					canonicalNodeID = resp.NodeId
				}
				tenantID = resp.TenantId
				clusterID = resp.ClusterId
				identityResolvedByControlPlane = tenantID != ""
				durableFingerprintMatch = quartermasterpb.NodeFingerprintMatchSource_NODE_FINGERPRINT_MATCH_SOURCE_UNSPECIFIED
				durableAdmissionEligible = identityResolvedByControlPlane
				registry.log.WithFields(logging.Fields{"node_id": canonicalNodeID, "tenant_id": tenantID, "cluster_id": clusterID}).Info("Edge node enrolled via Quartermaster")
				replaceCtx, replaceCancel := context.WithTimeout(context.Background(), 2*time.Second)
				replaceErr := endReplacedIdentities(replaceCtx, canonicalNodeID, nodeIdentityDigest(x.Register.GetNodeIdentityPublicKeyEd25519()))
				replaceCancel()
				if replaceErr != nil {
					registry.log.WithError(replaceErr).WithField("node_id", canonicalNodeID).Error("Could not refuse the node's replaced identity key; rejecting registration")
					cleanup()
					return status.Error(codes.Unavailable, "replaced node identity could not be refused")
				}
			}
			if fingerprintResolved || identityResolvedByControlPlane {
				proofCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				proofErr := consumeNodeIdentityProofFn(proofCtx, x.Register)
				cancel()
				if proofErr != nil {
					registry.log.WithError(proofErr).WithField("node_id", nodeID).Warn("Rejecting replayed or unpersistable node identity proof")
					cleanup()
					return status.Error(codes.Unauthenticated, "node identity proof was already used")
				}
			}

			if !identityResolvedFromLocalAdmission {
				clusterID = reconcileNodeCluster(stream.Context(), canonicalNodeID, clusterID, registry.log)
			}
			if isReleasedControlCluster(clusterID) {
				registry.log.WithFields(logging.Fields{"node_id": canonicalNodeID, "cluster_id": clusterID}).
					Info("Refusing Helmsman registration: cluster control moved to another Foghorn cell")
				cleanup()
				return status.Error(codes.Unavailable, "cluster control moved to another Foghorn cell")
			}
			if identityResolvedByControlPlane && durableAdmissionEligible {
				persistCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				persistErr := persistDurableNodeAdmission(persistCtx, canonicalNodeID, tenantID, clusterID, x.Register, durableFingerprintMatch)
				cancel()
				if persistErr != nil {
					incNodeAdmissionEvent("persist", "failure")
					registry.log.WithError(persistErr).WithField("node_id", canonicalNodeID).
						Warn("Could not persist authenticated node admission for control-plane outage recovery")
				} else {
					incNodeAdmissionEvent("persist", "success")
				}
			}

			// Allocate ordering state only after the node has proved possession of its
			// enrolled key and its identity has resolved. Garbage registrations therefore
			// cannot advance the node's durable ownership counter or create ownership state.
			fence, ferr := AllocateNodeControlFence(stream.Context(), canonicalNodeID)
			if ferr != nil {
				registry.log.WithError(ferr).WithField("node_id", nodeID).Error("Failed to allocate node control fence; rejecting registration")
				return status.Error(codes.Unavailable, "control fence allocation failed")
			}
			connFence = fence
			// Each registration owns its release channel: registering again on this stream retires the
			// earlier conn without ending the stream.
			release = make(chan struct{})
			// Keep the connection out of the dispatchable registry until every ownership
			// claim below succeeds.
			newConn := &conn{
				release:         release,
				stream:          stream,
				last:            time.Now(),
				registeredAt:    time.Now(),
				rawNodeID:       nodeID,
				peerAddr:        peerAddr,
				relayBaseURL:    strings.TrimRight(x.Register.GetRelayBaseUrl(), "/"),
				protocolVersion: x.Register.GetControlProtocolVersion(),
				fence:           fence,
				identityDigest:  nodeIdentityDigest(x.Register.GetNodeIdentityPublicKeyEd25519()),
			}
			newConn.mistRequestLogin = x.Register.GetMistRequestLogin()
			newConn.updateConnectionID = updateConnectionID
			newConn.updateResultsUnusable = x.Register.GetUpdateResultsUnusable()

			// Identity is now RESOLVED and authenticated. Acquire fenced Redis ownership of the CANONICAL id
			// (fail CLOSED on err/superseded) — this is the FIRST ownership mutation, so a registration rejected
			// during resolution above never touched any node's ownership. A strictly-higher fence already owning
			// the canonical id means a concurrent reconnect landed first → reject.
			if rs := GetRedisStore(); rs != nil {
				if identityResolvedByControlPlane {
					if err := rs.ClearNodeIdentityRefused(context.Background(), newConn.identityDigest); err != nil {
						registry.log.WithError(err).WithField("node_id", canonicalNodeID).Error("Failed to clear the node's refusal marker; rejecting registration (fail closed)")
						cleanup()
						return status.Error(codes.Unavailable, "node refusal state is unavailable")
					}
				}
				acquired, err := acquireRegistrationOwner(stream.Context(), rs, canonicalNodeID, connFence, state.ConnProtocol{ProtocolVersion: connProtocolVersion, ClusterID: clusterID})
				if err != nil {
					registry.log.WithError(err).WithField("node_id", canonicalNodeID).Error("Failed to acquire canonical conn owner in Redis; rejecting registration (fail closed)")
					cleanup()
					return status.Error(codes.Unavailable, "canonical conn owner acquisition failed")
				}
				if !acquired {
					registry.log.WithField("node_id", canonicalNodeID).Warn("A higher-fence connection already owns the canonical node; rejecting superseded registration")
					cleanup()
					return status.Error(codes.Aborted, "superseded by a newer control connection")
				}
			}

			// Install the fence acceptance floor + publish the fenced Ready=false artifact takeover marker on the
			// CANONICAL id so HA peers re-arm the artifact cordon for this connection. REQUIRED before dispatch
			// visibility; fail CLOSED (release the ownership just acquired) so a marker that can't be durably
			// published never leaves peers routing to a stale owner's Ready=true inventory.
			if ferr := state.DefaultManager().RecordNodeArtifactFence(canonicalNodeID, connFence); ferr != nil {
				releaseConnOwnerForDisconnect(canonicalNodeID, connFence, registry.log)
				cleanup()
				if errors.Is(ferr, state.ErrArtifactInventorySuperseded) {
					registry.log.WithField("node_id", canonicalNodeID).Warn("A higher-fence connection superseded this node's artifact takeover marker; rejecting superseded registration")
					return status.Error(codes.Aborted, "superseded by a newer control connection")
				}
				registry.log.WithError(ferr).WithField("node_id", canonicalNodeID).Error("Failed to publish artifact takeover marker; rejecting registration (fail closed)")
				return status.Error(codes.Unavailable, "artifact takeover marker publish failed")
			}

			// Renewal follows control-connection ownership. Reserve capacity for the publishers that
			// move with this node before making the connection dispatch-visible; otherwise a replica
			// failover could overload the placement job even though every original admission passed.
			releaseConnectionCapacity, capacityErr := reserveLocalIngestNodeConnection(canonicalNodeID, streamident.MaxPublishersPerFoghorn)
			if capacityErr != nil {
				releaseConnOwnerForDisconnect(canonicalNodeID, connFence, registry.log)
				cleanup()
				registry.log.WithError(capacityErr).WithField("node_id", canonicalNodeID).
					Error("Rejecting Helmsman registration: local placement-renewal capacity exhausted")
				return status.Error(codes.ResourceExhausted, "ingest placement-renewal capacity exhausted")
			}

			// Persist resolved tenant/cluster ownership + the peer IP on the CANONICAL (authenticated) node state.
			// This is the FIRST node connection-info write of the registration — deferred to here
			// (post-resolution) so only an authenticated node's canonical id ever mutates liveness/routing state
			// (the same-host-avoidance BinHost included). The self-asserted raw id is UNVERIFIED and is never
			// written to shared state; below, the loop's node id is rebound to the canonical id.
			if clusterID != "" {
				AddServedCluster(clusterID)
			}
			if tenantID != "" || clusterID != "" || host != "" {
				state.DefaultManager().SetNodeConnectionInfo(context.Background(), canonicalNodeID, host, tenantID, clusterID, nil)
			}
			if identityResolvedByControlPlane {
				// Quartermaster refuses nodes of a suspended tenant, so this one was reinstated.
				suspendedNodes.Delete(canonicalNodeID)
			}
			if fingerprintResolved {
				// Fingerprint resolution means Quartermaster already knows this node;
				// do not let a stale activation-probe flag from Redis keep it unroutable.
				state.DefaultManager().SetProbeVerified(canonicalNodeID, true)
			}

			// A successful re-register is the ONLY disarm for an
			// announced-restart window (besides finalization): heartbeats
			// can't disarm it because the pre-restart process keeps
			// heartbeating through its post-announce drain.
			state.DefaultManager().ClearNodePendingReconnect(canonicalNodeID)

			// Identity is fully resolved and the CANONICAL ownership fence is held (the raw asserted id is NOT
			// fenced — a global-monotonic fence would always let a new connection win, so it cannot certify an
			// alias). Stamp the resolved canonical id + cluster onto the (still-unpublished) conn so its
			// NodeSession is COMPLETE and IMMUTABLE, then publish it into the dispatchable registry. Every
			// command-dispatch path reads registry.conns, so nothing can route to this connection (or read an
			// incomplete session from it) before this point.
			if processor, ok := mistTriggerProcessor.(publisherAdmissionProcessor); ok && processor.PublisherAdmissionEnabled() {
				newConn.admissionToken = make([]byte, 32)
				if _, err := rand.Read(newConn.admissionToken); err != nil {
					return status.Error(codes.Internal, "cannot issue node admission session")
				}
			}
			newConn.canonicalID = canonicalNodeID
			newConn.clusterID = clusterID
			newConn.ownerTenantID = strings.TrimSpace(tenantID)
			connSession = newConn.session()

			// From here the node's IDENTITY is its authenticated CANONICAL id. The self-asserted raw id is
			// UNVERIFIED and is NOT an authorization alias: a divergent raw id could belong to another node on a
			// peer Foghorn, and local-registry absence is not HA-safe proof of ownership. Rebind the receive
			// loop's node id to canonical so EVERY subsequent path (registry publish, config dispatch, heartbeat
			// ownership refresh, relay authorization) uses only the proven identity — never the raw assertion.
			rawAssertedID := nodeID
			nodeID = canonicalNodeID
			if rawAssertedID != canonicalNodeID {
				registry.log.WithFields(logging.Fields{"canonical_node_id": canonicalNodeID, "asserted_node_id": rawAssertedID}).
					Info("Node registered under its canonical id; the divergent asserted raw id is not aliased (unverified)")
			}

			// Work dispatched to this node from here on went over this connection,
			// so the registration's job inventory only speaks for earlier work.
			registeredAt := time.Now()
			registry.mu.Lock()
			// BeginShutdown raises shuttingDown and then snapshots the registry
			// under this lock. A registration that started before shutdown and
			// reaches here after the snapshot would miss its reconnect window, the
			// going-away notice and the release, and its disconnect would mark a
			// healthy node unhealthy. Checking the flag under the lock means every
			// registration is either in the snapshot or handed off here.
			if shuttingDown.Load() {
				registry.mu.Unlock()
				deadline := time.Now().Add(state.RestartReconnectWindow())
				state.DefaultManager().SetNodePendingReconnect(canonicalNodeID, deadline)
				if rawAssertedID != canonicalNodeID {
					state.DefaultManager().SetNodePendingReconnect(rawAssertedID, deadline)
				}
				releaseConnectionCapacity()
				releaseConnOwnerForDisconnect(canonicalNodeID, connFence, registry.log)
				cleanup()
				return status.Error(codes.Unavailable, "foghorn is shutting down")
			}
			var retire *conn
			if prevConn, ok := registry.conns[canonicalNodeID]; ok && prevConn != newConn {
				retire = prevConn // a stale dispatcher must not send over the replaced connection
			}
			registry.conns[canonicalNodeID] = newConn
			registeredConn = newConn
			registry.mu.Unlock()
			releaseConnectionCapacity()
			// Retire the replaced connection OUTSIDE registry.mu (see retireConn): it is no longer the
			// registered conn, so retiring it can't block a new dispatch, only in-flight ones.
			if retire != nil {
				retireConn(retire)
			}
			registering["node_id"] = canonicalNodeID
			registry.log.WithFields(registering).Info("Helmsman registered")
			registering = nil
			if len(newConn.admissionToken) > 0 {
				if err := sendConnCredential(canonicalNodeID, newConn, &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_PublisherAdmissionSession{PublisherAdmissionSession: &ipcpb.PublisherAdmissionSession{NodeId: canonicalNodeID, Token: newConn.admissionToken}}}); err != nil {
					cleanup()
					if errors.Is(err, errConnAuthorityUnconfirmed) {
						return status.Error(codes.Unavailable, "control connection ownership is unconfirmed")
					}
					return err
				}
			}
			// Every replica's warm-up reads them, so they live in node state.
			state.DefaultManager().SetNodeMistPackageProofReported(canonicalNodeID, x.Register.GetMistPackageProof())
			state.DefaultManager().SetNodeLocalWarmupCheckReported(canonicalNodeID, x.Register.GetLocalWarmupCheck())
			state.DefaultManager().SetNodeCPUCores(canonicalNodeID, int(x.Register.GetCpuCores()))
			state.DefaultManager().TouchNode(canonicalNodeID, true)
			if newConn.features().RestreamAttemptFence {
				scheduleReconnectPushTargetRearmFn(canonicalNodeID, connFence, GetInstanceID(), registry.log)
			}
			if handler := currentNodeJobInventoryHandler(); handler != nil && newConn.features().ProcessingJobInventory {
				sessionConn := newConn
				current := func() bool {
					registry.mu.RLock()
					defer registry.mu.RUnlock()
					return registry.conns[canonicalNodeID] == sessionConn
				}
				go handler(canonicalNodeID, x.Register.GetActiveProcessingJobIds(), registeredAt, current)
			}
			go RedriveNodeDeletions(canonicalNodeID)
			scheduleNodeIngestReconcile(canonicalNodeID, newConn, x.Register, registry.log)

			// Hydrate the managed-stream lastSent map from the sidecar's
			// post-restart applied set so a Foghorn restart followed by a
			// DB-row removal still emits a Retract for the orphaned stream.
			// Runs after canonical-node-ID resolution so the hydrated
			// entries land under the same key connectedNodesInCluster will
			// later report; raw nodeID would miss when fingerprint
			// resolution rewrites the identifier.
			if applied := x.Register.GetAppliedManagedStreams(); len(applied) > 0 {
				hydrationID := canonicalNodeID
				if hydrationID == "" {
					hydrationID = nodeID
				}
				HydrateManagedStreamLastSentForNode(hydrationID, applied)
			}

			// Determine operational mode: DB-persisted wins over Helmsman's request
			operationalMode := resolveOperationalMode(canonicalNodeID, x.Register.GetRequestedMode())
			observeCtx, observeCancel := context.WithTimeout(context.Background(), 3*time.Second)
			observeErr := observeAppliedSeedVersion(observeCtx, canonicalNodeID, x.Register.GetAppliedConfigSeedVersion())
			observeCancel()
			if observeErr != nil {
				fields := logging.Fields{"node_id": canonicalNodeID, "applied_seed_version": x.Register.GetAppliedConfigSeedVersion()}
				if !canRetainAppliedConfigSeed(fingerprintResolved, x.Register.GetAppliedConfigSeedVersion()) {
					registry.log.WithError(observeErr).WithFields(fields).Error("Cannot validate durable ConfigSeed state for node without a usable local seed")
					cleanup()
					return status.Error(codes.Unavailable, "configuration version state is unavailable")
				}
				// Version observation is advisory for an authenticated reconnect.
				// If the local database cannot advance its counter, composition below
				// will fail to allocate/persist a replacement and the node retains its
				// already-applied durable seed.
				registry.log.WithError(observeErr).WithFields(fields).Warn("Could not advance ConfigSeed counter; retaining the node's locally applied seed")
			}
			seed, fallback := composeConfigSeedCandidate(canonicalNodeID, x.Register.GetRoles(), peerAddr, operationalMode, clusterID)
			if tenantID != "" {
				seed.TenantId = tenantID
				fallback.preserveTenant = false
			}
			stripWildcardSiteWithoutTLS(seed)
			seedErr := SendConfigSeedWithFallback(canonicalNodeID, seed, fallback)
			if seedErr != nil {
				fields := logging.Fields{"node_id": canonicalNodeID, "applied_seed_version": x.Register.GetAppliedConfigSeedVersion()}
				if !canRetainAppliedConfigSeed(fingerprintResolved, x.Register.GetAppliedConfigSeedVersion()) {
					state.DefaultManager().SetProbeVerified(canonicalNodeID, false)
					registry.log.WithError(seedErr).WithFields(fields).Error("Rejecting node without a usable ConfigSeed")
					cleanup()
					return status.Error(codes.Unavailable, "node configuration is unavailable")
				}
				// The authenticated reconnect keeps its already-applied local seed.
				// A failure to allocate or persist a replacement must not convert a
				// Foghorn database outage into a media-plane outage.
				registry.log.WithError(seedErr).WithFields(fields).Warn("Node retained its locally applied ConfigSeed")
			}

			// Fresh enrollments without a usable site are not routable.
			if !fingerprintResolved && (seed.GetSite() == nil || seed.GetSite().GetEdgeDomain() == "") {
				state.DefaultManager().SetProbeVerified(canonicalNodeID, false)
				registry.log.WithField("node_id", canonicalNodeID).Warn("Fresh enrollment produced no site config; node marked unverified")
			}

			// Activation: reconnecting nodes (fingerprint resolved) are already verified
			// (ProbeVerified defaults to true in newNodeState). Fresh enrollments get
			// probed — Foghorn verifies the HTTPS endpoint before routing traffic.
			if !fingerprintResolved && seed.GetSite() != nil && seed.GetSite().GetEdgeDomain() != "" {
				state.DefaultManager().SetProbeVerified(canonicalNodeID, false)
				go probeEdgeActivation(canonicalNodeID, seed.GetSite().GetEdgeDomain(), canonicalNodeID)
			}

			// Forward hardware specs to Quartermaster if present
			if quartermasterClient != nil && (x.Register.CpuCores != nil || x.Register.MemoryGb != nil || x.Register.DiskGb != nil) {
				go func(reg *ipcpb.Register, nid string) {
					hwCtx, hwCancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer hwCancel()
					err := quartermasterClient.UpdateNodeHardware(hwCtx, &quartermasterpb.UpdateNodeHardwareRequest{
						NodeId:   nid,
						CpuCores: reg.CpuCores,
						MemoryGb: reg.MemoryGb,
						DiskGb:   reg.DiskGb,
					})
					if err != nil {
						registry.log.WithFields(logging.Fields{
							"node_id": nid,
							"error":   err,
						}).Warn("Failed to update node hardware specs in Quartermaster")
					} else {
						registry.log.WithFields(logging.Fields{
							"node_id":   nid,
							"cpu_cores": reg.GetCpuCores(),
							"memory_gb": reg.GetMemoryGb(),
							"disk_gb":   reg.GetDiskGb(),
						}).Info("Updated node hardware specs in Quartermaster")
					}
				}(x.Register, canonicalNodeID)
			}

			// Register per-capability service instances for DNS routing
			if quartermasterClient != nil && clusterID != "" {
				go func(reg *ipcpb.Register, nid, cid, addr string) {
					peerHost, _, _ := net.SplitHostPort(addr)
					if peerHost == "" {
						peerHost = addr
					}
					caps := map[string]bool{
						"edge-egress":     reg.GetCapEdge(),
						"edge-ingest":     reg.GetCapIngest(),
						"edge-storage":    reg.GetCapStorage(),
						"edge-processing": reg.GetCapProcessing(),
					}
					healthEp := "/api"
					for svcType, enabled := range caps {
						if !enabled {
							continue
						}
						capCtx, capCancel := context.WithTimeout(context.Background(), 5*time.Second)
						_, err := quartermasterClient.BootstrapService(capCtx, &quartermasterpb.BootstrapServiceRequest{
							Type:           svcType,
							Version:        version.Version,
							Protocol:       "http",
							HealthEndpoint: &healthEp,
							Port:           18008,
							AdvertiseHost:  &peerHost,
							Host:           peerHost,
							ClusterId:      &cid,
							NodeId:         &nid,
						})
						capCancel()
						if err != nil {
							registry.log.WithFields(logging.Fields{
								"node_id":      nid,
								"service_type": svcType,
								"error":        err,
							}).Warn("Failed to register edge capability service instance")
						} else {
							registry.log.WithFields(logging.Fields{
								"node_id":      nid,
								"service_type": svcType,
							}).Info("Registered edge capability service instance")
						}
					}
				}(x.Register, canonicalNodeID, clusterID, peerAddr)
			}
		case *ipcpb.ControlMessage_ArtifactDeleted:
			// SECURITY: the payload node_id is node-asserted and could name ANOTHER node — the DB callback below
			// uses it to remove an artifact_nodes placement + emit a LOST event, so a connection could evict a
			// peer's placement by naming it. Overwrite it with the authenticated CANONICAL session id BEFORE any
			// consumer reads it (both consumers are spawned after this synchronous write, so there is no race).
			if x.ArtifactDeleted != nil {
				x.ArtifactDeleted.NodeId = connSession.NodeID()
				// A legacy direct-delivery payload has no explicit deletion time;
				// its envelope timestamp supplies the same ordering boundary.
				if x.ArtifactDeleted.GetDeletedAtMs() <= 0 && msg.GetSentAt() != nil {
					x.ArtifactDeleted.DeletedAtMs = msg.GetSentAt().AsTime().UnixMilli()
				}
			}
			dispatchDurableDelivery(work, stream, session.NodeID(), msg.GetDurableDeliveryId(), func() error {
				if x.ArtifactDeleted == nil {
					return nil
				}
				return artifactDeletedHandler(context.Background(), x.ArtifactDeleted)
			})
		case *ipcpb.ControlMessage_Heartbeat:
			if nodeID != "" {
				canonicalNodeID := nodeID
				registry.mu.Lock()
				c := registry.conns[nodeID]
				if c != nil && c.stream == stream {
					c.last = time.Now()
					if c.canonicalID != "" {
						canonicalNodeID = c.canonicalID
					}
				}
				registry.mu.Unlock()
				if c == nil || c.stream != stream {
					return nil
				}
				state.DefaultManager().TouchNode(nodeID, true)
				if canonicalNodeID != nodeID {
					state.DefaultManager().TouchNode(canonicalNodeID, true)
				}
				// Refresh the verified-applied set for the managed-stream
				// reconciler: Heartbeat carries the sidecar's current
				// applied snapshot so Foghorn detects Mist-add failures
				// (where the wire Apply succeeded but Mist rejected the
				// config) and re-emits on the next reconciler tick.
				if hb := x.Heartbeat; hb != nil {
					UpdateVerifiedAppliedFromHeartbeat(canonicalNodeID, hb.GetAppliedManagedStreams())
					if hb.GetLiveIngestGenerationsReported() {
						scheduleReportedIngestReconcile(canonicalNodeID, c, hb.GetLiveIngestGenerations(), registry.log)
					}
				}
				// HA: refresh connection ownership TTL under the fence. If a higher-fence connection has
				// taken over (a reconnect landed on another instance), this stream is superseded and MUST
				// close — that is how the losing connection is torn down after ownership handoff.
				if err := keepConnOwnership(canonicalNodeID); err != nil {
					return err
				}
			}
		case *ipcpb.ControlMessage_DvrStartRequest:
			registry.log.WithFields(logging.Fields{
				"node_id":       nodeID,
				"internal_name": x.DvrStartRequest.GetInternalName(),
			}).Error("Rejected DVRStartRequest from edge control stream; DVR starts must use Foghorn StartDVR")
		case *ipcpb.ControlMessage_DvrProgress:
			// Handle DVR progress updates from storage Helmsman
			work.run(func() { processDVRProgress(x.DvrProgress, session, registry.log) })
		case *ipcpb.ControlMessage_DvrStopped:
			// Handle DVR completion from storage Helmsman
			dispatchDurableDelivery(work, stream, session.NodeID(), msg.GetDurableDeliveryId(), func() error {
				return processDVRStopped(x.DvrStopped, session, msg.GetSentAt(), registry.log)
			})
		case *ipcpb.ControlMessage_MistTrigger:
			// Handle MistServer trigger forwarding from Helmsman
			incMistTrigger(x.MistTrigger.GetTriggerType(), x.MistTrigger.GetBlocking(), "received")
			// Arm the announced-restart window synchronously, before the
			// goroutine dispatch: helmsman exits ~500ms after announcing,
			// and once disconnect cleanup runs, processMistTrigger drops
			// the trigger as coming from a stale stream — the announce
			// would be lost exactly when it matters.
			if nu := x.MistTrigger.GetNodeLifecycleUpdate(); nu != nil {
				// Bind the report to THIS connection's authenticated identity: the downstream
				// processor keys memory/Redis/Postgres off nu.NodeId, so a stale/malformed sidecar
				// must not be able to name another node in its payload. Overwrite it with the canonical
				// session id (log a mismatch), never the raw registry key.
				if pid := nu.GetNodeId(); pid != "" && pid != connSession.NodeID() && registry.log != nil {
					registry.log.WithFields(logging.Fields{"conn_node_id": connSession.NodeID(), "payload_node_id": pid}).
						Warn("Node lifecycle payload node_id != connection node_id; using connection identity")
				}
				nu.NodeId = connSession.NodeID()
				// Stamp THIS connection's ownership fence onto the report (the sidecar leaves it 0);
				// Foghorn owns cross-reconnect ordering, so the fence is attached here on receive.
				nu.ArtifactsConnectionFence = connFence
				if nu.GetEventType() == state.EventNodeRestarting {
					armRestartWindow(nodeID, stream, registry.log)
				}
			}
			work.run(func() { processMistTrigger(x.MistTrigger, session, stream, registry.log) })
		case *ipcpb.ControlMessage_FreezePermissionRequest:
			// Handle freeze permission request from Helmsman (cold storage). Admission is bound to THIS
			// session — the protocol version AND the ownership fence captured at Register — so a goroutine
			// dispatched from a since-superseded connection neither admits under a newer version nor claims
			// an attempt for a connection that no longer owns the node.
			work.run(func() {
				processFreezePermissionRequest(x.FreezePermissionRequest, session.NodeID(), protocolVersion, messageFence, stream, registry.log)
			})
		case *ipcpb.ControlMessage_FreezeProgress:
			// Handle freeze progress updates from Helmsman
			work.run(func() { processFreezeProgress(x.FreezeProgress, session.NodeID(), registry.log) })
		case *ipcpb.ControlMessage_CanDeleteRequest:
			// Handle can-delete check from Helmsman (dual-storage architecture)
			work.run(func() { processCanDeleteRequest(x.CanDeleteRequest, session.NodeID(), stream, registry.log) })
		case *ipcpb.ControlMessage_HeldClipCutsRequest:
			work.run(func() { processHeldClipCutsRequest(x.HeldClipCutsRequest, stream, registry.log) })
		case *ipcpb.ControlMessage_RelayResolveRequest:
			// Read-through relay resolution: sidecar wants presigned URLs +
			// chapter refs for an asset it's about to serve over
			// /internal/artifact/*. Same control-stream pattern as CanDelete.
			// Bound to the authenticated CANONICAL identity (nodeID was rebound to canonical at Register); the
			// grant is minted here and authorized in AuthorizeRelayPull below against the same canonical id —
			// mint↔authorize bind to one PROVEN identity, and nodeMayServeTenant reads only canonical state.
			work.run(func() { processRelayResolveRequest(x.RelayResolveRequest, session.NodeID(), stream, registry.log) })
		case *ipcpb.ControlMessage_DvrRepairFiles:
			work.run(func() { processDVRRepairFiles(x.DvrRepairFiles, session.NodeID(), stream, registry.log) })
		case *ipcpb.ControlMessage_DvrRepairUploadResult:
			work.run(func() { processDVRRepairUploadResult(x.DvrRepairUploadResult, session.NodeID(), registry.log) })
		case *ipcpb.ControlMessage_DvrSourceRequest:
			work.run(func() { processDVRSourceRequest(x.DvrSourceRequest, session.NodeID(), stream, registry.log) })
		case *ipcpb.ControlMessage_AuthorizeRelayPullRequest:
			// Serving edge asks Foghorn to authorize an inbound peer-relay pull against the grant Foghorn minted
			// at resolve time, bound to the same authenticated CANONICAL identity as the mint (consistent
			// mint↔authorize), on top of the opaque grant (exact path + hash + 5-min TTL + origin-cluster-only).
			work.run(func() {
				processAuthorizeRelayPullRequest(x.AuthorizeRelayPullRequest, session.NodeID(), stream, registry.log)
			})
		case *ipcpb.ControlMessage_PlaybackGrantRequest:
			work.run(func() { processPlaybackGrantRequest(x.PlaybackGrantRequest, session.NodeID(), stream, registry.log) })
		case *ipcpb.ControlMessage_StopSessionsResult:
			acceptStopSessionsResult(x.StopSessionsResult, connSession)
		case *ipcpb.ControlMessage_DrainStreamResponse:
			// Correlated completion of a prior-owner drain dispatched by the admission-effects
			// worker. unloaded=false with an empty error means the stream was already absent — an
			// idempotent success. A reported error leaves the obligation leg pending for retry.
			work.run(func() { processDrainStreamResponse(x.DrainStreamResponse, session, registry.log) })
		case *ipcpb.ControlMessage_ActivatePushTargetsResult:
			// Correlated completion of a push-target activation dispatched by the admission-effects
			// worker. Only converged=true from the connection that is STILL current completes the
			// leg; a reconnect re-arms active outputs under its higher authenticated fence, so a
			// delayed result from the retired connection must not settle the replay.
			settleActivation := func(result *ipcpb.ActivatePushTargetsResult, session NodeSession, protocolVersion int32) {
				activationNodeID := session.NodeID()
				if protocolVersion >= RestreamAttemptFenceProtocolMin && strings.TrimSpace(result.GetActivationAttempt()) == "" {
					incRestreamReconcile("activate", "missing_attempt")
					registry.log.WithField("node_id", activationNodeID).Warn("Attempt-capable sidecar returned an attempt-less push-target acknowledgement")
					return
				}
				if result.GetTargetRevision() == 0 {
					if protocolVersion >= RestreamRevisionFenceProtocolMin {
						incRestreamReconcile("activate", "missing_revision")
						registry.log.WithField("node_id", activationNodeID).Warn("Revision-capable sidecar returned a revision-less push-target acknowledgement")
						return
					}
					lookupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					revision, err := ResolveAdmissionTargetRevision(lookupCtx, activationNodeID, result.GetSourceGeneration())
					cancel()
					if err != nil {
						incRestreamReconcile("activate", "legacy_revision_lookup_failed")
						registry.log.WithError(err).WithField("node_id", activationNodeID).Warn("Failed to resolve legacy push-target acknowledgement revision")
						return
					}
					result = proto.CloneOf(result)
					result.TargetRevision = revision
				}
				terminalFailure := activationResultHasTerminalConfigurationFailure(result)
				if !result.GetConverged() && !terminalFailure {
					incRestreamReconcile("activate", "retryable_failure")
					registry.log.WithFields(logging.Fields{
						"node_id":     activationNodeID,
						"stream_name": result.GetStreamName(),
						"error":       result.GetError(),
					}).Warn("Push-target activation did not converge; obligation leg stays pending")
					return
				}
				current, ok := currentNodeSession(activationNodeID)
				if !ok || current.Fence != session.Fence {
					incRestreamReconcile("activate", "stale_result")
					registry.log.WithFields(logging.Fields{
						"node_id": activationNodeID, "connection_fence": session.Fence,
					}).Warn("Ignoring push-target activation acknowledgement from a retired control connection")
					return
				}
				if strings.TrimSpace(result.GetActivationAttempt()) != "" {
					attemptCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					attemptCurrent, err := AdmissionPushTargetAttemptCurrent(
						attemptCtx, activationNodeID, result.GetSourceGeneration(), result.GetTargetRevision(), result.GetActivationAttempt(),
					)
					cancel()
					if err != nil || !attemptCurrent {
						incRestreamReconcile("activate", "stale_attempt")
						registry.log.WithError(err).WithFields(logging.Fields{
							"node_id": activationNodeID, "target_revision": result.GetTargetRevision(),
						}).Warn("Ignoring push-target acknowledgement outside the current durable activation attempt")
						return
					}
				}
				if !processPushTargetActivationOutcome(activationNodeID, result, terminalFailure, registry.log) {
					return
				}
				ackCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := MarkAdmissionActivationDone(
					ackCtx, activationNodeID, result.GetSourceGeneration(), result.GetActivationAttempt(), session.Fence, result.GetTargetRevision(),
				); err != nil {
					incRestreamReconcile("activate", "persist_failed")
					registry.log.WithError(err).WithField("node_id", activationNodeID).Warn("Failed to record activation acknowledgement")
				} else if terminalFailure {
					incRestreamReconcile("activate", "terminal_failure")
					registry.log.WithFields(logging.Fields{
						"node_id": activationNodeID, "stream_name": result.GetStreamName(),
						"target_revision": result.GetTargetRevision(),
					}).Warn("Push-target activation revision settled with a terminal configuration failure")
				} else {
					incRestreamReconcile("activate", "converged")
				}
			}
			work.run(func() { settleActivation(x.ActivatePushTargetsResult, session, protocolVersion) })
		case *ipcpb.ControlMessage_DeactivatePushTargetsResult:
			settleDeactivation := func(result *ipcpb.DeactivatePushTargetsResult, session NodeSession) {
				reportingNodeID := session.NodeID()
				if !result.GetConverged() {
					incRestreamReconcile("deactivate", "retryable_failure")
					registry.log.WithFields(logging.Fields{
						"node_id": reportingNodeID, "stream_name": result.GetStreamName(), "error": result.GetError(),
					}).Warn("Push-target deactivation did not converge; offline obligation stays pending")
					return
				}
				current, ok := currentNodeSession(reportingNodeID)
				if !ok || current.Fence != session.Fence {
					incRestreamReconcile("deactivate", "stale_result")
					registry.log.WithFields(logging.Fields{
						"node_id": reportingNodeID, "connection_fence": session.Fence,
					}).Warn("Ignoring push-target deactivation acknowledgement from a retired control connection")
					return
				}
				ackCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if pushTargetDeactivationHandler == nil {
					incRestreamReconcile("deactivate", "cleanup_unavailable")
					registry.log.WithField("node_id", reportingNodeID).Error("Push-target deactivation cleanup is unavailable; offline obligation stays pending")
					return
				}
				if err := pushTargetDeactivationHandler(reportingNodeID, result); err != nil {
					incRestreamReconcile("deactivate", "cleanup_failed")
					registry.log.WithError(err).WithField("node_id", reportingNodeID).Warn("Push-target deactivation cleanup failed; offline obligation stays pending")
					return
				}
				if err := MarkOfflineTeardownDone(ackCtx, reportingNodeID, result.GetSourceGeneration()); err != nil {
					incRestreamReconcile("deactivate", "persist_failed")
					registry.log.WithError(err).WithField("node_id", reportingNodeID).Warn("Failed to record deactivation acknowledgement")
				} else {
					incRestreamReconcile("deactivate", "converged")
				}
			}
			work.run(func() { settleDeactivation(x.DeactivatePushTargetsResult, session) })
		case *ipcpb.ControlMessage_SyncComplete:
			// Handle sync completion from Helmsman (dual-storage architecture)
			var nodeClockCompletedAtMs int64
			if msg.GetSentAt() != nil {
				nodeClockCompletedAtMs = msg.GetSentAt().AsTime().UnixMilli()
			}
			dispatchDurableDelivery(work, stream, session.NodeID(), msg.GetDurableDeliveryId(), func() error {
				return processSyncCompleteAt(x.SyncComplete, session.NodeID(), nodeClockCompletedAtMs, registry.log)
			})
		case *ipcpb.ControlMessage_ModeChangeRequest:
			work.run(func() { processModeChangeRequest(x.ModeChangeRequest, session.NodeID(), stream, registry.log) })
		case *ipcpb.ControlMessage_UpdateApplyResult:
			dispatchDurableDelivery(work, stream, session.NodeID(), msg.GetDurableDeliveryId(), func() error {
				return ProcessDeliveredUpdateApplyResult(x.UpdateApplyResult, UpdateResultDelivery{
					AttemptID: msg.GetRequestId(), DeliveryID: msg.GetDurableDeliveryId(),
				}, session.NodeID(), registry.log)
			})
		case *ipcpb.ControlMessage_ValidateEdgeTokenRequest:
			work.run(func() {
				processValidateEdgeToken(msg.GetRequestId(), x.ValidateEdgeTokenRequest, session.NodeID(), stream, registry.log)
			})
		case *ipcpb.ControlMessage_EdgeMistAdminSessionRequest:
			work.run(func() {
				processEdgeMistAdminSession(msg.GetRequestId(), x.EdgeMistAdminSessionRequest, session.NodeID(), stream, registry.log)
			})
		case *ipcpb.ControlMessage_ProcessingJobResult:
			if x.ProcessingJobResult.GetStatus() == "cache_update" {
				// Refresh cached overrides before returning so the restarted push
				// reads the latest value from Helmsman.
				// A cache observation is ephemeral and never carries a delivery id.
				if err := processProcessingJobResult(x.ProcessingJobResult, session.NodeID(), registry.log); err != nil {
					registry.log.WithError(err).WithField("node_id", connSession.NodeID()).Debug("Processing cache update did not commit")
				}
			} else {
				dispatchDurableDelivery(work, stream, session.NodeID(), msg.GetDurableDeliveryId(), func() error {
					return processProcessingJobResult(x.ProcessingJobResult, session.NodeID(), registry.log)
				})
			}
		case *ipcpb.ControlMessage_ProcessingJobProgress:
			work.run(func() { processProcessingJobProgress(x.ProcessingJobProgress, session.NodeID(), registry.log) })
		case *ipcpb.ControlMessage_MediaIndexBuilt:
			work.run(func() { processMediaIndexBuilt(x.MediaIndexBuilt, session.NodeID(), registry.log) })
		case *ipcpb.ControlMessage_VodVersionDropResult:
			work.run(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				HandleVodVersionDropResult(ctx, session.NodeID(), x.VodVersionDropResult)
			})
		case *ipcpb.ControlMessage_StreamTranscodeDegraded:
			work.run(func() { processStreamTranscodeDegraded(x.StreamTranscodeDegraded, session.NodeID(), registry.log) })
		case *ipcpb.ControlMessage_ThumbnailUploadRequest:
			work.run(func() {
				processThumbnailUploadRequest(msg.GetRequestId(), x.ThumbnailUploadRequest, session.NodeID(), protocolVersion, stream, registry.log)
			})
		case *ipcpb.ControlMessage_ThumbnailUploaded:
			// Every exit of a thumbnail completion either publishes or leaves the
			// durable attempt to the recovery reconciler, so it is acknowledged
			// once handled.
			dispatchDurableDelivery(work, stream, session.NodeID(), msg.GetDurableDeliveryId(), func() error {
				processThumbnailUploaded(x.ThumbnailUploaded, session.NodeID(), registry.log)
				return nil
			})
		case *ipcpb.ControlMessage_RecordDvrSegmentRequest:
			work.run(func() { processRecordDVRSegment(x.RecordDvrSegmentRequest, session.NodeID(), stream, registry.log) })
		case *ipcpb.ControlMessage_MarkDvrSegmentUploaded:
			dispatchDurableDelivery(work, stream, session.NodeID(), msg.GetDurableDeliveryId(), func() error {
				return processMarkDVRSegmentUploaded(x.MarkDvrSegmentUploaded, session.NodeID(), registry.log)
			})
		case *ipcpb.ControlMessage_DvrSegmentDropped:
			dispatchDurableDelivery(work, stream, session.NodeID(), msg.GetDurableDeliveryId(), func() error {
				return processDVRSegmentDropped(x.DvrSegmentDropped, session.NodeID(), registry.log)
			})
		case *ipcpb.ControlMessage_EvictableSegmentsRequest:
			work.run(func() {
				processEvictableSegmentsRequest(x.EvictableSegmentsRequest, session.NodeID(), stream, registry.log)
			})
		case *ipcpb.ControlMessage_RestoreLocalSegmentIndexRequest:
			work.run(func() {
				processRestoreLocalSegmentIndexRequest(x.RestoreLocalSegmentIndexRequest, session.NodeID(), stream, registry.log)
			})
		case *ipcpb.ControlMessage_ConfigSeedApplyResult:
			if x.ConfigSeedApplyResult != nil {
				ackCtx, cancel := context.WithTimeout(stream.Context(), 5*time.Second)
				err := acceptConfigSeedApplyResult(ackCtx, configSeedApplyAckWriter, connSession, x.ConfigSeedApplyResult)
				cancel()
				if err != nil {
					if errors.Is(err, errConfigSeedApplyAckIdentityMissing) {
						return status.Error(codes.FailedPrecondition, err.Error())
					}
					registry.log.WithError(err).WithField("node_id", connSession.NodeID()).Error("Failed to durably accept ConfigSeed apply ACK")
					return status.Error(codes.Unavailable, "ConfigSeed apply ACK persistence failed")
				}
			}
			// Persisted (or empty): acknowledged off the receive loop, which
			// must not block on a Send to a Helmsman that is not reading.
			if id := msg.GetDurableDeliveryId(); id != "" {
				work.run(func() { sendDurableDeliveryAck(stream, id, nil) })
			}
		}
	}
	if nodeID != "" {
		canonicalID := nodeID
		if c, ok := currentControlConn(nodeID, stream); ok && c.canonicalID != "" {
			canonicalID = c.canonicalID
		}
		cleanupControlDisconnect(nodeID, canonicalID, stream, registry.log)
		registry.log.WithField("node_id", nodeID).Info("Helmsman disconnected")
	}
	if supersededStream {
		return status.Error(codes.Aborted, "control connection was superseded")
	}
	if releasedToControlCell {
		registry.log.WithField("node_id", nodeID).Info("Released Helmsman control stream to its cluster's new control cell")
		return status.Error(codes.Unavailable, "cluster control moved to another Foghorn cell")
	}
	return nil
}

type controlReceive struct {
	msg *ipcpb.ControlMessage
	err error
}

// controlReceiver is the stream's only receiver. It calls Recv once per
// request, so a message is read only after the Connect loop has finished
// handling the previous one, and the loop can stop waiting on release.
type controlReceiver struct {
	requests chan struct{}
	messages chan controlReceive
}

func receiveControlMessages(stream ipcpb.HelmsmanControl_ConnectServer) *controlReceiver {
	receiver := &controlReceiver{requests: make(chan struct{}, 1), messages: make(chan controlReceive)}
	go func() {
		defer close(receiver.messages)
		for {
			select {
			case <-receiver.requests:
			case <-stream.Context().Done():
				return
			}
			msg, err := stream.Recv()
			select {
			case receiver.messages <- controlReceive{msg: msg, err: err}:
			case <-stream.Context().Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return receiver
}

// request asks for the next message. The loop requests only after receiving
// the previous message, so the one-slot buffer is always free.
func (r *controlReceiver) request() {
	select {
	case r.requests <- struct{}{}:
	default:
	}
}

// activationResultHasTerminalConfigurationFailure distinguishes failures that
// can only be repaired by changing the desired target revision from runtime
// failures that the durable admission worker must retry. Bounded reason enums
// identify terminal targets. Free-form envelope text is never classification
// input: settle only when every inactive target has a bounded terminal reason.
func processPushTargetActivationOutcome(nodeID string, result *ipcpb.ActivatePushTargetsResult, terminalFailure bool, logger logging.Logger) bool {
	if pushTargetActivationResultHandler != nil {
		if err := pushTargetActivationResultHandler(nodeID, result); err != nil {
			if !terminalFailure {
				incRestreamReconcile("activate", "identity_bind_failed")
				logger.WithError(err).WithField("node_id", nodeID).Warn("Failed to bind push-target runtime identities; obligation leg stays pending")
				return false
			}
			// Terminal cleanup reconstructs its exact dispatched set from the
			// attempt-scoped durable snapshot when process-local identity was lost.
			incRestreamReconcile("activate", "identity_fallback")
			logger.WithError(err).WithField("node_id", nodeID).
				Info("Using durable push-target identities for terminal activation cleanup")
		}
	}
	if !terminalFailure {
		return true
	}
	if terminalPushTargetActivationHandler == nil {
		incRestreamReconcile("activate", "cleanup_unavailable")
		logger.WithField("node_id", nodeID).Error("Terminal push-target activation cleanup is unavailable; obligation leg stays pending")
		return false
	}
	if err := terminalPushTargetActivationHandler(nodeID, result); err != nil {
		incRestreamReconcile("activate", "cleanup_failed")
		logger.WithError(err).WithField("node_id", nodeID).Warn("Terminal push-target activation cleanup failed; obligation leg stays pending")
		return false
	}
	return true
}

func activationResultHasTerminalConfigurationFailure(result *ipcpb.ActivatePushTargetsResult) bool {
	if result == nil {
		return false
	}
	foundTerminal := false
	for _, target := range result.GetTargets() {
		if target.GetActive() {
			continue
		}
		switch target.GetReason() {
		case ipcpb.RestreamReason_RESTREAM_REASON_DESTINATION_REJECTED,
			ipcpb.RestreamReason_RESTREAM_REASON_CONFIGURATION_ERROR:
			foundTerminal = true
		default:
			return false
		}
	}
	return foundTerminal
}

func processDrainStreamResponse(resp *ipcpb.DrainStreamResponse, session NodeSession, logger logging.Logger) bool {
	nodeID := session.NodeID()
	if resp.GetError() != "" {
		logger.WithFields(logging.Fields{
			"node_id":      nodeID,
			"runtime_name": resp.GetRuntimeName(),
			"error":        resp.GetError(),
		}).Warn("Prior-owner drain reported failure; obligation leg stays pending")
		return false
	}
	// Drain completion is durable once the stream is absent, so unlike
	// push-target activation it does not need to be re-armed after a Mist
	// restart. It still must come from the currently authenticated control
	// connection: a retired stream cannot settle obligations after node
	// ownership has moved to a newer fence.
	current, ok := currentNodeSession(nodeID)
	if !ok || current.Fence != session.Fence {
		logger.WithFields(logging.Fields{
			"node_id": nodeID, "connection_fence": session.Fence,
		}).Warn("Ignoring drain acknowledgement from a retired control connection")
		return false
	}
	ackCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := MarkAdmissionDrainDone(ackCtx, nodeID, resp.GetSourceGeneration()); err != nil {
		logger.WithError(err).WithField("node_id", nodeID).Warn("Failed to record drain acknowledgement")
	}
	if tenantID := resp.GetTenantId(); tenantID != "" {
		if _, tenantErr := uuid.Parse(tenantID); tenantErr != nil {
			return false
		}
		ackCtx = context.WithValue(ackCtx, ctxkeys.KeyTenantID, tenantID)
	}
	if err := MarkOfflinePublisherDrainDone(ackCtx, nodeID, resp.GetSourceGeneration()); err != nil {
		logger.WithError(err).WithField("node_id", nodeID).Warn("Failed to record retired publisher drain acknowledgement")
	}
	return true
}

const (
	// How long a node told this instance is going away gets to finish the
	// requests it has in flight and close the stream itself, before the stream
	// is ended for it.
	shutdownDrainWindow = 3 * time.Second
	shutdownNoticeSend  = 2 * time.Second
)

// shuttingDown refuses new control streams while this instance drains. A node
// redials the moment it is told to, and must land on another instance.
var shuttingDown atomic.Bool

// BeginShutdown hands this instance's control connections to the rest of the
// cell. The nodes behind them are healthy and about to reconnect elsewhere, so
// the disconnect that follows must not mark them unhealthy or withdraw them
// from DNS: each gets the reconnect window a node gets when it announces its own
// restart. A node that does not come back falls out through heartbeat
// staleness instead.
//
// closeListeners runs after new streams are refused and before nodes are told to
// go, so an immediate redial cannot land back on this instance. Each node is
// then told to go, has shutdownDrainWindow to let its in-flight requests be
// answered and close the stream itself, and is released if it has not. A
// Helmsman that predates the notice ignores it and is released the same way.
func BeginShutdown(ctx context.Context, closeListeners func(), log logging.Logger) {
	shuttingDown.Store(true)
	if registry == nil {
		if closeListeners != nil {
			closeListeners()
		}
		return
	}
	type local struct {
		id string
		c  *conn
	}
	registry.mu.RLock()
	conns := make([]local, 0, len(registry.conns))
	for nodeID, c := range registry.conns {
		conns = append(conns, local{id: nodeID, c: c})
	}
	registry.mu.RUnlock()

	deadline := time.Now().Add(state.RestartReconnectWindow())
	for _, entry := range conns {
		state.DefaultManager().SetNodePendingReconnect(entry.id, deadline)
		if entry.c.canonicalID != "" && entry.c.canonicalID != entry.id {
			state.DefaultManager().SetNodePendingReconnect(entry.c.canonicalID, deadline)
		}
	}
	if closeListeners != nil {
		closeListeners()
	}
	notice := &ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_GoingAway{GoingAway: &ipcpb.GoingAway{Reason: "shutdown"}},
	}
	var notified sync.WaitGroup
	for _, entry := range conns {
		notified.Add(1)
		go func() {
			defer notified.Done()
			if err := sendOnConnBounded(ctx, entry.id, entry.c, notice, shutdownNoticeSend); err != nil && log != nil {
				log.WithError(err).WithField("node_id", entry.id).Debug("Could not tell a node this instance is going away; it reconnects when the stream ends")
			}
		}()
	}
	notified.Wait()

	drained := time.NewTimer(shutdownDrainWindow)
	defer drained.Stop()
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for waiting := true; waiting; {
		registry.mu.RLock()
		remaining := len(registry.conns)
		registry.mu.RUnlock()
		if remaining == 0 {
			break
		}
		select {
		case <-poll.C:
		case <-drained.C:
			waiting = false
		case <-ctx.Done():
			waiting = false
		}
	}
	for _, entry := range conns {
		entry.c.releaseControl()
	}
	if log != nil {
		log.WithField("nodes", len(conns)).Info("Handed control connections to the rest of the cell")
	}
}

// CleanupLocalConnOwners removes Redis conn_owner keys for currently connected nodes,
// but only when the key still belongs to this instance.
func CleanupLocalConnOwners(ctx context.Context) {
	rs := GetRedisStore()
	if rs == nil {
		return
	}

	instanceID := GetInstanceID()
	advertiseAddr := GetAdvertiseAddr()
	if instanceID == "" || advertiseAddr == "" {
		return
	}

	owned := make([]removedConn, 0)
	registry.mu.RLock()
	for nodeID, c := range registry.conns {
		owned = append(owned, removedConn{id: nodeID, fence: c.fence})
	}
	registry.mu.RUnlock()

	for _, rc := range owned {
		deleted, err := rs.DeleteConnOwnerIfMatch(ctx, rc.id, instanceID, advertiseAddr, rc.fence)
		if err != nil {
			registry.log.WithError(err).WithField("node_id", rc.id).Warn("Failed to clean conn owner during shutdown")
			continue
		}
		if deleted {
			registry.log.WithField("node_id", rc.id).Info("Cleaned conn owner during shutdown")
		}
	}
}

// sendOnConnBounded runs a gate-fenced send with a caller deadline (the earlier of timeout and ctx).
// stream.Send has no cancellation primitive of its own (gRPC flow control can block it indefinitely),
// so this deadline does not pretend to stop the underlying write goroutine. A timeout is treated as
// evidence the connection is DEAD (a healthy peer drains
// its receive window in milliseconds): the connection is RETIRED — superseded flag set and unlinked
// from the registry — so every queued or future sender aborts instead of piling more commands
// behind the stalled write, and dispatches fail fast with ErrNotConnected until the node
// re-registers on a fresh stream. The one stalled Send may remain until the old transport closes
// and may still be delivered; every worker-driven destructive command is therefore fenced at
// Helmsman by both transport age and exact ingest generation (prior owner for drain, admitted
// generation for activation, ended generation for deactivation).
func sendOnConnBounded(ctx context.Context, nodeID string, c *conn, msg *ipcpb.ControlMessage, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() {
		c.sendGate.Lock()
		defer c.sendGate.Unlock()
		if c.superseded.Load() || !connIsCurrentlyRegistered(nodeID, c) {
			done <- ErrConnSuperseded
			return
		}
		done <- c.stream.Send(msg)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		retireStalledConn(nodeID, c)
		return fmt.Errorf("control-stream send to %s canceled: %w", nodeID, ctx.Err())
	case <-timer.C:
		retireStalledConn(nodeID, c)
		return fmt.Errorf("control-stream send to %s timed out after %s; connection retired", nodeID, timeout)
	}
}

// retireStalledConn retires a connection whose Send exceeded its deadline: flags it superseded (all
// queued/future senders abort) and unlinks it from the registry if it is still the current entry,
// so new dispatches fail fast rather than queueing behind a dead peer.
func retireStalledConn(nodeID string, c *conn) {
	retireConn(c)
	registry.mu.Lock()
	if cur, ok := registry.conns[nodeID]; ok && cur == c {
		delete(registry.conns, nodeID)
	}
	registry.mu.Unlock()
}

// SendLocalDrainStream dispatches a prior-owner drain over the named node's local bidi stream.
// Used by the admission-effects worker when a projection change replaced the publisher on this
// node. Gated to THIS connection generation: the superseded check and the Send are atomic under
// sendGate, so a command is never transmitted over a stream a reconnect already retired.
func SendLocalDrainStream(ctx context.Context, nodeID string, req *ipcpb.DrainStreamRequest) error {
	if registry == nil {
		return ErrNotConnected
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	msg := &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_DrainStreamRequest{DrainStreamRequest: req},
		SentAt:  timestamppb.Now(),
	}
	return sendOnConnBounded(ctx, nodeID, c, msg, 5*time.Second)
}

// SendDrainStream sends a DrainStreamRequest to the named node, relaying
// via HA if the target's bidi stream is held by a different Foghorn
// instance.
func SendDrainStream(ctx context.Context, nodeID string, req *ipcpb.DrainStreamRequest) error {
	err := SendLocalDrainStream(ctx, nodeID, req)
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if relayErr := commandRelay.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_DrainStream{DrainStream: req},
	}); relayErr != nil {
		return relayFailure(err, relayErr)
	}
	return nil
}

func SendLocalDVRStart(nodeID string, req *ipcpb.DVRStartRequest) error {
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	msg := &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_DvrStartRequest{DvrStartRequest: req},
		SentAt:  timestamppb.Now(),
	}
	return c.stream.Send(msg)
}

// SendDVRStart sends a DVRStartRequest to the given node, relaying via HA if needed.
func SendDVRStart(nodeID string, req *ipcpb.DVRStartRequest) error {
	if req.GetDvrHash() == "" {
		return sendDVRStart(nodeID, req)
	}
	source := ""
	if stream := state.DefaultManager().GetStreamState(req.GetInternalName()); stream != nil {
		source = stream.NodeID
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	legs, err := reserveJobBandwidth(ctx, "dvr:"+req.GetDvrHash(), req.GetInternalName(), source, nodeID)
	if err != nil {
		return err
	}
	if err = sendDVRStart(nodeID, req); err != nil {
		releasePendingJobBandwidth(legs)
		return err
	}
	activateJobBandwidth(legs)
	return nil
}

func sendDVRStart(nodeID string, req *ipcpb.DVRStartRequest) error {
	err := SendLocalDVRStart(nodeID, req)
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if relayErr := commandRelay.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_DvrStart{DvrStart: req},
	}); relayErr != nil {
		return relayFailure(err, relayErr)
	}
	return nil
}

func SendLocalDVRStop(nodeID string, req *ipcpb.DVRStopRequest) error {
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	msg := &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_DvrStopRequest{DvrStopRequest: req},
		SentAt:  timestamppb.Now(),
	}
	return c.stream.Send(msg)
}

// SendDVRStop sends a DVRStopRequest to the given node, relaying via HA if needed.
func SendDVRStop(nodeID string, req *ipcpb.DVRStopRequest) error {
	err := SendLocalDVRStop(nodeID, req)
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if relayErr := commandRelay.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_DvrStop{DvrStop: req},
	}); relayErr != nil {
		return relayFailure(err, relayErr)
	}
	return nil
}

func SendLocalClipDelete(nodeID string, req *ipcpb.ClipDeleteRequest) error {
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	msg := &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_ClipDelete{ClipDelete: req},
		SentAt:  timestamppb.Now(),
	}
	return c.stream.Send(msg)
}

// SendClipDelete sends a ClipDeleteRequest to the given node, relaying via HA if needed.
func SendClipDelete(nodeID string, req *ipcpb.ClipDeleteRequest) error {
	err := SendLocalClipDelete(nodeID, req)
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if relayErr := commandRelay.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_ClipDelete{ClipDelete: req},
	}); relayErr != nil {
		return relayFailure(err, relayErr)
	}
	return nil
}

func SendLocalDVRDelete(nodeID string, req *ipcpb.DVRDeleteRequest) error {
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	msg := &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_DvrDelete{DvrDelete: req},
		SentAt:  timestamppb.Now(),
	}
	return c.stream.Send(msg)
}

// SendDVRDelete sends a DVRDeleteRequest to the given node, relaying via HA if needed.
func SendDVRDelete(nodeID string, req *ipcpb.DVRDeleteRequest) error {
	err := SendLocalDVRDelete(nodeID, req)
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if relayErr := commandRelay.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_DvrDelete{DvrDelete: req},
	}); relayErr != nil {
		return relayFailure(err, relayErr)
	}
	return nil
}

func SendLocalVodDelete(nodeID string, req *ipcpb.VodDeleteRequest) error {
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	msg := &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_VodDelete{VodDelete: req},
		SentAt:  timestamppb.Now(),
	}
	return c.stream.Send(msg)
}

// SendVodDelete sends a VodDeleteRequest to the given node, relaying via HA if needed.
func SendVodDelete(nodeID string, req *ipcpb.VodDeleteRequest) error {
	err := SendLocalVodDelete(nodeID, req)
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if relayErr := commandRelay.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_VodDelete{VodDelete: req},
	}); relayErr != nil {
		return relayFailure(err, relayErr)
	}
	return nil
}

// IngestSessionOutcome is the typed lifecycle result of MintIngestSession, so the caller can
// distinguish an admissible session from a trigger whose session has ALREADY ENDED (which must be
// denied, not admitted — see the AlreadyEnded value). Only meaningful when the returned error is nil.
type IngestSessionOutcome int

// IngestAuthoritySnapshot identifies the immutable signed policy generation
// accepted for one publisher session. A nil/absent snapshot is retained only
// for connected-mode and pre-v0.3.0 compatibility; outage admission always
// supplies a complete snapshot.
type IngestAuthoritySnapshot struct {
	MediaAuthorityID       string
	MediaAuthorityVersion  int64
	TenantAuthorityVersion int64
	ProcessesJSON          string
	CapacityMaxStreams     int32
}

// IngestSessionRequest is one accepted PUSH_REWRITE's publisher identity.
type IngestSessionRequest struct {
	TenantID     string
	NodeID       string
	InternalName string
	// StreamID is the public stream UUID. A new generation with one emits
	// stream.connected in the mint transaction and records it for the session's
	// stream.live and stream.idle; without one the session emits none of them.
	StreamID string
	// PlaybackID is the stream's public playback ID from the admission that
	// minted the session; stream.connected carries it.
	PlaybackID      string
	Protocol        publicv1.IngestProtocol
	ConnectorPID    int64
	TriggerUUID     string
	StartedAtMillis int64
	// DVRIntent is the durable DVR start intent (JSON of the StartDVR inputs) for a
	// record:true session, or nil for a non-recording session.
	DVRIntent            []byte
	IngestClusterID      string
	StrictLeaseOwner     bool
	RuntimeLayoutVersion int32
	PublisherLeaseEpoch  int64
	DecisionExpiresAt    time.Time
	Authority            *IngestAuthoritySnapshot
	// PublisherAddress is the network address Mist's PUSH_REWRITE reported for
	// the publisher. A new generation records it; an empty value stores NULL.
	PublisherAddress string
}

// ingestPublisherAddress bounds a reported publisher address to the stored
// column width; Mist reports a bare IP literal, which always fits.
func ingestPublisherAddress(raw string) string {
	address := strings.TrimSpace(raw)
	if len(address) > 64 {
		return ""
	}
	return address
}

const (
	// IngestSessionActive: an OPEN session backs this push — freshly minted, an idempotent
	// duplicate of the same connection, or a same-node PID-reuse replacement. The push may be
	// admitted; the returned id is the durable generation.
	IngestSessionActive IngestSessionOutcome = iota + 1
	// IngestSessionAlreadyEnded: this EXACT trigger's connector has already been closed (its own
	// PUSH_INPUT_CLOSE won the race and ended it first). The returned id is the existing ended
	// session's when one was already inserted; it is empty when a durable close-before-insert
	// tombstone, or the node's report that it answered this execution to Mist without an accept
	// (AbandonIngestAdmission), prevented any session from being minted. In either case the caller MUST deny/no-op
	// admission side effects (input state, capacity, drain, Decklog, DVR) for a connector that is
	// already gone.
	IngestSessionAlreadyEnded
	// IngestSessionRejectedDuplicate: a DIFFERENT active publisher already holds this stream (on
	// this or another node / replica). The DB, under the stream-scoped advisory lock, is the
	// authority for single-publisher-per-stream; the caller MUST deny the push. A genuine reconnect
	// succeeds once the incumbent's session is ended by its close or STREAM_END, or at once on another
	// node when the incumbent's node has no control connection (takeover). Returned id is empty.
	IngestSessionRejectedDuplicate
	// IngestSessionRejectedCapacity means the tenant already has the maximum
	// number of active publisher sessions allowed by the authority snapshot.
	IngestSessionRejectedCapacity
	ingestSessionTakeoverRequired
	// IngestSessionAuthorityChanged refuses a pending retry with different
	// configuration from the generation already prepared for that execution.
	IngestSessionAuthorityChanged
)

// ingestStreamAdvisoryLockKey is the (tenant, stream) advisory-lock key that serializes ingest
// admission (MintIngestSession) and close (FinalizeIngestSessionClose) across replicas. BOTH MUST
// use this exact key so a close-before-insert fully serializes against the mint. Length-prefixed,
// colon-joined so distinct (tenant, stream) pairs never collide; NUL is avoided because hashtext()
// rejects 0x00.
func ingestStreamAdvisoryLockKey(tenantID, internalName string) string {
	return strconv.Itoa(len(tenantID)) + ":" + tenantID + ":" + strconv.Itoa(len(internalName)) + ":" + internalName
}

func ingestTenantCapacityAdvisoryLockKey(tenantID string) string {
	return "tenant-capacity:" + strconv.Itoa(len(tenantID)) + ":" + tenantID
}

// MintIngestSession durably mints — or idempotently returns — the ingest session for
// a publisher connection identified by (tenant, node, MistServer connector PID), fenced
// by the start trigger's UUID/time. Foghorn calls this on an ACCEPTED PUSH_REWRITE,
// BEFORE launching any async DVR work, and binds the recording to the returned session
// id. A same-node reconnect is a NEW connector process → a new PID → a new session, so
// its recording is genuinely fresh.
//
// Idempotency + PID-reuse fencing, serialized by the (tenant, stream) advisory lock so the
// identity comparison always runs against a committed predecessor (never two inserters
// racing) and the partial-unique active-PID index is never violated: a repeat PUSH_REWRITE
// for the same connection (same trigger UUID, same stream) returns the existing session; a
// PID the OS reused for a NEWER connector (different UUID, later start) ends the stale
// still-active session (its PUSH_INPUT_CLOSE was lost) AND atomically claims its orphaned
// DVR's stop, then mints fresh; a DIFFERENT-UUID OLDER trigger is REJECTED (a stale
// reordered trigger for a superseded connection must not borrow the replacement generation);
// a same-UUID different-stream is rejected. A publisher on a DIFFERENT node supersedes the
// incumbent (ended_reason superseded_by_new_node) only while the incumbent's node has no control
// connection to any replica, checked through the node retirement guard; while that node is
// connected, or its presence is unreadable, the new publisher is a duplicate. A different connector
// on the SAME node supersedes an incumbent still pending past IngestAdmissionWindow (ended_reason
// admission_lapsed): that admission's answer never reached Mist, so Mist refused the push. Fails
// CLOSED (returns an error) when db is nil —
// a push cannot be admitted without a durable generation.
//
// The DVR intent is written in the SAME insert as the session so a record:true stream's
// recording obligation is durable before the push is approved — DVRIntentRecovery replays
// it if the async StartDVR is lost to a crash. On a duplicate/idempotent path the existing
// row's intent is kept.
//
// Stream lifecycle events commit in the same transaction: a fresh generation emits
// stream.connected, and a superseded generation ended here emits stream.idle first. An
// idempotent re-fire of the same trigger returns the existing session and emits nothing.
func MintIngestSession(ctx context.Context, req IngestSessionRequest, logger logging.Logger) (string, IngestSessionOutcome, error) {
	tenantID, nodeID, internalName := req.TenantID, req.NodeID, req.InternalName
	connectorPID, triggerUUID, startedAtMillis := req.ConnectorPID, req.TriggerUUID, req.StartedAtMillis
	dvrIntent, ingestClusterID := req.DVRIntent, req.IngestClusterID
	streamID := req.StreamID
	if _, parseErr := uuid.Parse(streamID); streamID != "" && parseErr != nil {
		// The stream ID only keys lifecycle events; a malformed one must not deny the publisher.
		logger.WithField("stream_id", streamID).Warn("Ingest session stream ID is not a UUID; the session emits no stream lifecycle events")
		streamID = ""
	}
	if db == nil {
		// Fail CLOSED: without a DB we cannot persist the session identity the source-presence
		// fence and DVR obligation depend on, so the caller must deny the push rather than admit
		// one with no durable generation. (Production always wires db; tests inject a mock DB.)
		return "", 0, fmt.Errorf("ingest session cannot be persisted: no database configured")
	}
	if tenantID == "" || nodeID == "" || connectorPID <= 0 || triggerUUID == "" || startedAtMillis <= 0 {
		// Fail closed on any missing Mist identity: every Mist HTTP trigger carries X-PID,
		// X-Trigger-UUID and X-Trigger-UnixMillis, so an absent value is a malformed/non-Mist
		// request that must not mint an unidentifiable session (the schema CHECKs reject it too).
		return "", 0, fmt.Errorf("ingest session missing required identity: tenant=%q node=%q pid=%d trigger_uuid=%q started_millis=%d", tenantID, nodeID, connectorPID, triggerUUID, startedAtMillis)
	}
	authoritySnapshot := req.Authority
	if authoritySnapshot != nil {
		hasAuthority := strings.TrimSpace(authoritySnapshot.MediaAuthorityID) != "" || authoritySnapshot.MediaAuthorityVersion != 0 || authoritySnapshot.TenantAuthorityVersion != 0
		if hasAuthority && (strings.TrimSpace(authoritySnapshot.MediaAuthorityID) == "" || authoritySnapshot.MediaAuthorityVersion <= 0 || authoritySnapshot.TenantAuthorityVersion <= 0) {
			return "", 0, errors.New("ingest authority snapshot requires identity and positive object/tenant versions")
		}
		if !hasAuthority && strings.TrimSpace(authoritySnapshot.ProcessesJSON) == "" && authoritySnapshot.CapacityMaxStreams <= 0 {
			return "", 0, errors.New("empty ingest session snapshot")
		}
		if authoritySnapshot.CapacityMaxStreams < 0 {
			return "", 0, errors.New("ingest session capacity limit cannot be negative")
		}
	}
	var isolatedInsert []byte
	if req.RuntimeLayoutVersion < 0 || req.RuntimeLayoutVersion > 1 {
		return "", 0, errors.New("unsupported publisher runtime layout")
	}
	if req.RuntimeLayoutVersion == 1 {
		if !req.StrictLeaseOwner || req.PublisherLeaseEpoch <= 0 || streamID == "" {
			return "", 0, errors.New("isolated publisher requires a fenced lease and stream identity")
		}
		generation := uuid.NewString()
		runtimeName, err := streamident.BoundRuntimeName(internalName, streamident.RuntimePublisher, generation)
		if err != nil {
			return "", 0, err
		}
		payload := preparePublisherRequest{TenantID: tenantID, NodeID: nodeID, InternalName: internalName, StreamID: streamID, ConnectorPID: connectorPID,
			TriggerUUID: triggerUUID, StartedAtMillis: startedAtMillis, DVRIntent: dvrIntent, IngestClusterID: ingestClusterID,
			Authority: authoritySnapshot, StrictLeaseOwner: true, PublisherLeaseEpoch: req.PublisherLeaseEpoch, Generation: generation,
			RuntimeLayoutVersion: 1, RuntimeName: runtimeName, PublisherAddress: ingestPublisherAddress(req.PublisherAddress)}
		isolatedInsert, err = json.Marshal(payload)
		if err != nil {
			return "", 0, err
		}
	}
	// The tenant advisory lock serializes capped count+insert decisions only when each waiter sees
	// rows committed before it acquired the lock. Make that PostgreSQL dependency explicit: under
	// REPEATABLE READ a transaction could retain the snapshot it took while waiting and miss the
	// preceding admission.
	var sessionID string
	var outcome IngestSessionOutcome
	var staleStopClaims []DVRStopClaim // dispatched AFTER commit (PID-reuse / takeover orphan stop)
	var takeoverSessionID, takeoverNodeID, lapsedSessionID string
	var takeover ingestTakeoverGuard
	defer takeover.releaseGuard()
	err := database.WithRetryablePostgresTx(ctx, db, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(tx *sql.Tx) error {
		sessionID, outcome, staleStopClaims = "", 0, nil
		q := foghorndb.New(tx)
		// An execution its node already answered to Mist without an accept has no publisher: Mist
		// refused it and never delivers it again. The execution lock orders this check against
		// AbandonIngestAdmission, which ends whatever this mint commits if it commits first. It is
		// taken before the tenant and stream locks; the abandonment holds no other lock with it.
		if lockErr := q.LockIngestStream(ctx, ingestAdmissionTriggerLockKey(nodeID, triggerUUID)); lockErr != nil {
			return fmt.Errorf("acquire ingest admission execution lock: %w", lockErr)
		}
		abandoned, abandonedErr := q.IngestAdmissionAbandoned(ctx, foghorndb.IngestAdmissionAbandonedParams{NodeID: nodeID, StartTriggerUuid: triggerUUID})
		if abandonedErr != nil {
			return fmt.Errorf("check abandoned ingest admission: %w", abandonedErr)
		}
		if abandoned {
			outcome = IngestSessionAlreadyEnded
			return nil
		}
		// Serialize every tenant admission before taking the narrower stream lock.
		// Capped and unlimited authority generations can overlap during rollout or
		// an outage; taking this lock unconditionally keeps a capped count+insert
		// atomic against either generation. PostgreSQL is the shared authority, so
		// cache state can neither revoke nor strand a publisher.
		if lockErr := q.LockIngestStream(ctx, ingestTenantCapacityAdvisoryLockKey(tenantID)); lockErr != nil {
			return fmt.Errorf("acquire ingest-session tenant capacity lock: %w", lockErr)
		}

		// STREAM-scoped advisory lock: serialize ALL admissions for this (tenant, stream) — across
		// Foghorn REPLICAS, since the lock is held in the shared per-cell database. This is the HA
		// authority the process-local StreamRegistry cannot be: two replicas handling PUSH_REWRITEs for
		// the same stream on different nodes contend here, so exactly one wins the admission decision.
		// A (node, PID)-scoped lock could not provide this — two nodes' admissions for one stream would
		// never contend on it. A connector PID maps to exactly one stream, so the stream lock also
		// subsumes same-PID serialization. FinalizeIngestSessionClose takes the SAME lock, so a close-before-insert fully
		// serializes against this mint (the close's tombstone is committed before the mint reads it, or
		// this mint commits before the close runs and the close ends the row). Released on commit/rollback.
		if lockErr := q.LockIngestStream(ctx, ingestStreamAdvisoryLockKey(tenantID, internalName)); lockErr != nil {
			return fmt.Errorf("acquire ingest-session stream lock: %w", lockErr)
		}

		// 1. Has THIS exact trigger EXECUTION (keyed (tenant, node, UUID); the UUID identifies one trigger
		// firing and is stable across its blocking-trigger retries) already minted a session? Resolves
		// idempotent re-fires and the already-ended race without consulting the stream incumbent.
		uuidRow, uuidErr := q.LockIngestSessionByTrigger(ctx, foghorndb.LockIngestSessionByTriggerParams{
			TenantID: tenantID, NodeID: nodeID, StartTriggerUuid: triggerUUID,
		})
		switch {
		case uuidErr == nil:
			uuidID, uuidStream, uuidEnded, uuidPID := uuidRow.ID, uuidRow.StreamInternalName, uuidRow.Ended, uuidRow.ConnectorPid
			if uuidStream != internalName || uuidPID != connectorPID {
				// Same trigger UUID bound to a DIFFERENT stream or connector PID — an anomaly (a UUID
				// identifies one trigger execution, which belongs to one connector admitting one
				// stream). A same-UUID/different-PID replay is not a retry of the persisted connection;
				// fail closed rather than resume a row whose identity does not match the caller.
				outcome = IngestSessionRejectedDuplicate
				return nil
			}
			if uuidEnded {
				// This exact trigger already CLOSED (its own PUSH_INPUT_CLOSE won the race). Deny — never
				// re-admit an already-gone connector.
				sessionID, outcome = uuidID, IngestSessionAlreadyEnded
				return nil
			}
			// Idempotent duplicate PUSH_REWRITE for the SAME still-open connection.
			sessionID, outcome = uuidID, IngestSessionActive
			return nil
		case errors.Is(uuidErr, sql.ErrNoRows):
			// New trigger UUID — fall through to the stream-incumbent decision.
		default:
			return fmt.Errorf("look up ingest session by trigger UUID: %w", uuidErr)
		}

		// 2. Is a DIFFERENT publisher already the ACTIVE source for this STREAM? At most one row here
		// (uq_foghorn_ingest_sessions_active_per_stream). Under the stream lock this is the authoritative
		// single-publisher decision.
		var staleSessionID, staleNodeID string
		var staleOffline OfflineEffectIntent
		takeoverSessionID, takeoverNodeID, lapsedSessionID = "", "", ""
		inc, incErr := q.LockActiveStreamIngestSession(ctx, foghorndb.LockActiveStreamIngestSessionParams{TenantID: tenantID, StreamInternalName: internalName})
		switch {
		case incErr == nil:
			incID, incNode, incPID, incMillis := inc.ID, inc.NodeID, inc.ConnectorPid, inc.StartedAtUnixMillis
			// An incumbent holds the stream. Three cases supersede it:
			//   - the OS reused this exact (node, PID) for a NEWER connector while the incumbent's row
			//     lingers (its close was lost): a same-connection-slot replacement, ended right here;
			//   - a different connector on the same node while the incumbent is a pending admission past
			//     IngestAdmissionWindow: Mist never received that PUSH_REWRITE's answer and refused the
			//     push, so the incumbent can never become the source (ended here as admission_lapsed);
			//   - the publisher reached a DIFFERENT node while the incumbent's node has no control
			//     connection to any replica: the stream moves to the new node (takeover, applied below
			//     once the tombstone and capacity checks admit the new publisher).
			// Anything else is a duplicate publisher and is REJECTED to protect the incumbent: a second
			// publisher while the incumbent's node is connected, a different PID on the same node while
			// the incumbent is projected or inside its admission window, an older/equal trigger time, or
			// an incumbent node whose presence cannot be read.
			if incNode != nodeID {
				if takeover.absent(ctx, incNode) {
					takeoverSessionID, takeoverNodeID = incID, incNode
					break
				}
				fields := logging.Fields{
					"internal_name": internalName, "node_id": nodeID,
					"incumbent_node_id": incNode, "incumbent_generation": incID,
				}
				if takeover.err != nil {
					logger.WithError(takeover.err).WithFields(fields).Warn("Refusing ingest takeover: incumbent node's control presence is unknown")
				} else {
					logger.WithFields(fields).Warn("Refusing ingest takeover: incumbent node is connected and still owns the stream")
				}
				outcome = IngestSessionRejectedDuplicate
				return nil
			}
			if incPID == connectorPID && startedAtMillis > incMillis {
				if endErr := q.EndSupersededPIDIngestSession(ctx, foghorndb.EndSupersededPIDIngestSessionParams{SessionID: incID, EndedAtUnixMillis: sql.NullInt64{Int64: startedAtMillis, Valid: true}}); endErr != nil {
					return fmt.Errorf("end stale ingest session on PID reuse: %w", endErr)
				}
				if idleErr := domainevents.StreamIdle(ctx, tx, tenantID, streamID, req.PlaybackID, incID, StreamEndReason(ingestEndedSupersededPIDReuse)); idleErr != nil {
					return idleErr
				}
				claims, claimErr := ClaimDVRStops(ctx, tx, `ingest_generation = $1::uuid AND tenant_id::text = $2`, incID, tenantID)
				if claimErr != nil {
					return fmt.Errorf("claim stale DVR stop on PID reuse: %w", claimErr)
				}
				staleStopClaims = claims
				staleSessionID = incID
				staleNodeID = incNode
				staleOffline = OfflineEffectIntent{SetNodeOffline: true, TeardownStream: true, BroadcastOffline: true}
			} else if incPID != connectorPID {
				lapsed, lapsedErr := endLapsedPendingIngestSessionTx(ctx, tx, tenantID, internalName, nodeID, inc.StartTriggerUuid, req.PlaybackID)
				if errors.Is(lapsedErr, sql.ErrNoRows) {
					outcome = IngestSessionRejectedDuplicate
					return nil
				}
				if lapsedErr != nil {
					return lapsedErr
				}
				claims, claimErr := ClaimDVRStops(ctx, tx, `ingest_generation = $1::uuid AND tenant_id::text = $2`, lapsed.SessionID, tenantID)
				if claimErr != nil {
					return fmt.Errorf("claim DVR stop of a lapsed admission: %w", claimErr)
				}
				staleStopClaims = claims
				staleSessionID = incID
				staleNodeID = incNode
				// The lapsed session never projected a source, so there is nothing to take offline.
				staleOffline = OfflineEffectIntent{}
				lapsedSessionID = incID
			} else {
				outcome = IngestSessionRejectedDuplicate
				return nil
			}
		case errors.Is(incErr, sql.ErrNoRows):
			// No active publisher — mint fresh below.
		default:
			return fmt.Errorf("look up active stream ingest session: %w", incErr)
		}

		// 2b. Close-before-insert tombstone: did a PUSH_INPUT_CLOSE for THIS connector already commit
		// while no session row existed (concurrent dispatch / WAL redelivery processed the close before
		// this rewrite)? Under the shared stream lock, a tombstone whose close event is at or after this
		// session's start means the publisher is already gone — deny rather than mint an active session
		// for a dead connector. The event-time bound (close >= start) keeps a genuine LATER reconnect on
		// a reused (node, PID) — which starts after the old close — from being blocked.
		tombstoned, tsErr := q.IngestCloseTombstoneExists(ctx, foghorndb.IngestCloseTombstoneExistsParams{
			TenantID: tenantID, NodeID: nodeID, ConnectorPid: connectorPID,
			StreamInternalName: internalName, CloseUnixMillis: startedAtMillis,
		})
		if tsErr != nil {
			return fmt.Errorf("check ingest close tombstone: %w", tsErr)
		}
		if tombstoned {
			if staleSessionID != "" {
				revision, revisionErr := nextSourceRevision(ctx, tx, tenantID, internalName)
				if revisionErr != nil {
					return revisionErr
				}
				if enqueueErr := enqueueOfflineEffectTx(ctx, tx, tenantID, internalName, staleNodeID, staleSessionID, revision, staleOffline); enqueueErr != nil {
					return enqueueErr
				}
			}
			outcome = IngestSessionAlreadyEnded
			return nil
		}

		// Count after PID supersession so replacing a stale connector for the same
		// stream is capacity-neutral. The tenant lock makes count+insert atomic
		// against admissions for different streams.
		if authoritySnapshot != nil && authoritySnapshot.CapacityMaxStreams > 0 {
			activeCount, countErr := q.CountActiveTenantIngestSessions(ctx, tenantID)
			if countErr != nil {
				return fmt.Errorf("count active tenant ingest sessions: %w", countErr)
			}
			if takeoverSessionID != "" {
				// The incumbent is still counted here; the takeover replaces it one for one.
				activeCount--
			}
			if activeCount >= authoritySnapshot.CapacityMaxStreams {
				// A newer connector on the same (node, PID), or a lapsed admission, proves the old
				// generation is stale even when the successor cannot be admitted. Retire that generation
				// and its obligations; rolling this transaction back would resurrect a publisher Mist has
				// already replaced or refused.
				if staleSessionID != "" {
					revision, revisionErr := nextSourceRevision(ctx, tx, tenantID, internalName)
					if revisionErr != nil {
						return revisionErr
					}
					if enqueueErr := enqueueOfflineEffectTx(ctx, tx, tenantID, internalName, staleNodeID, staleSessionID, revision, staleOffline); enqueueErr != nil {
						return enqueueErr
					}
				}
				outcome = IngestSessionRejectedCapacity
				return nil
			}
		}

		if takeoverSessionID != "" {
			// The incumbent node is held off conn_owner by the takeover guard until this commits, so it
			// cannot re-register between the absence check and the supersession. The new generation's
			// projection replaces the source, and its admission effect drains the old node's buffer
			// when that node reconnects, so the offline effect queued for a confirmed incumbent owes
			// only its stream_end: the old node may never send its own STREAM_END.
			superseded, endErr := q.EndSupersededNodeIngestSession(ctx, foghorndb.EndSupersededNodeIngestSessionParams{
				SessionID: takeoverSessionID, TenantID: tenantID, NodeID: takeoverNodeID,
			})
			if endErr != nil {
				return fmt.Errorf("end ingest session superseded by a new node: %w", endErr)
			}
			end, encodeErr := platformEndedStreamEnd(tenantID, internalName, superseded.StreamID, takeoverNodeID, superseded.ClusterID,
				takeoverSessionID, superseded.ProjectionState, IngestEndedSupersededByNewNode, superseded.EndedAtUnixMillis)
			if encodeErr != nil {
				return fmt.Errorf("encode superseded session end: %w", encodeErr)
			}
			if end != nil {
				revision, revisionErr := nextSourceRevision(ctx, tx, tenantID, internalName)
				if revisionErr != nil {
					return revisionErr
				}
				if enqueueErr := enqueueOfflineEffectTx(ctx, tx, tenantID, internalName, takeoverNodeID, takeoverSessionID, revision, OfflineEffectIntent{DecklogTrigger: end}); enqueueErr != nil {
					return enqueueErr
				}
			}
			if idleErr := domainevents.StreamIdle(ctx, tx, tenantID, streamID, req.PlaybackID, takeoverSessionID, StreamEndReason(IngestEndedSupersededByNewNode)); idleErr != nil {
				return idleErr
			}
			claims, claimErr := ClaimDVRStops(ctx, tx, `ingest_generation = $1::uuid AND tenant_id::text = $2`, takeoverSessionID, tenantID)
			if claimErr != nil {
				return fmt.Errorf("claim superseded DVR stop on takeover: %w", claimErr)
			}
			staleStopClaims = claims
		}

		// 3. Mint. No ON CONFLICT clause: the stream lock has already serialized this decision, and the
		// partial unique (tenant, stream) / (tenant, node, PID) / (tenant, node, UUID) indexes are the
		// durable backstop — a violation here means a bug or lock-hash collision, so surface it (fail
		// closed) rather than silently absorb it.
		var newID string
		var insErr error
		if len(isolatedInsert) > 0 {
			newID, insErr = q.InsertIsolatedIngestSession(ctx, isolatedInsert)
		} else if authoritySnapshot == nil {
			newID, insErr = q.InsertIngestSession(ctx, foghorndb.InsertIngestSessionParams{
				TenantID: tenantID, NodeID: nodeID, StreamInternalName: internalName, ConnectorPid: connectorPID,
				StartTriggerUuid: triggerUUID, StartedAtUnixMillis: startedAtMillis,
				DvrIntent: sql.NullString{String: string(dvrIntent), Valid: len(dvrIntent) > 0}, IngestClusterID: ingestClusterID,
				StreamID: streamID, PublisherAddress: ingestPublisherAddress(req.PublisherAddress),
			})
		} else {
			newID, insErr = q.InsertIngestSessionWithAuthority(ctx, foghorndb.InsertIngestSessionWithAuthorityParams{
				TenantID: tenantID, NodeID: nodeID, StreamInternalName: internalName, ConnectorPid: connectorPID,
				StartTriggerUuid: triggerUUID, StartedAtUnixMillis: startedAtMillis,
				DvrIntent: sql.NullString{String: string(dvrIntent), Valid: len(dvrIntent) > 0}, IngestClusterID: ingestClusterID,
				StreamID:               streamID,
				MediaAuthorityID:       sql.NullString{String: strings.TrimSpace(authoritySnapshot.MediaAuthorityID), Valid: strings.TrimSpace(authoritySnapshot.MediaAuthorityID) != ""},
				MediaAuthorityVersion:  sql.NullInt64{Int64: authoritySnapshot.MediaAuthorityVersion, Valid: authoritySnapshot.MediaAuthorityVersion > 0},
				TenantAuthorityVersion: sql.NullInt64{Int64: authoritySnapshot.TenantAuthorityVersion, Valid: authoritySnapshot.TenantAuthorityVersion > 0},
				ProcessesJson:          authoritySnapshot.ProcessesJSON,
				CapacityMaxStreams:     authoritySnapshot.CapacityMaxStreams,
				PublisherAddress:       ingestPublisherAddress(req.PublisherAddress),
			})
		}
		if insErr != nil {
			return fmt.Errorf("insert ingest session: %w", insErr)
		}
		if streamID != "" {
			if connErr := domainevents.StreamConnected(ctx, tx, tenantID, streamID, req.PlaybackID, req.Protocol, newID); connErr != nil {
				return connErr
			}
		}
		sessionID, outcome = newID, IngestSessionActive
		return nil
	})
	if err != nil {
		return "", 0, err
	}
	takeover.releaseGuard()
	if takeoverSessionID != "" && outcome == IngestSessionActive {
		logger.WithFields(logging.Fields{
			"internal_name":         internalName,
			"node_id":               nodeID,
			"ingest_generation":     sessionID,
			"superseded_node_id":    takeoverNodeID,
			"superseded_generation": takeoverSessionID,
		}).Info("Ingest takeover: publisher admitted on a new node while the previous node has no control connection; previous session superseded")
	}
	if lapsedSessionID != "" {
		logger.WithFields(logging.Fields{
			"internal_name":         internalName,
			"node_id":               nodeID,
			"ingest_generation":     sessionID,
			"outcome":               outcome,
			"superseded_generation": lapsedSessionID,
			"admission_window":      IngestAdmissionWindow.String(),
		}).Warn("Ended a pending ingest session whose admission window passed without projection: Mist never received its PUSH_REWRITE answer and refused that push")
	}
	// The superseded session's orphaned DVR stop (if any) is durable now — dispatch best-effort.
	// Only the PID-reuse and takeover supersession paths populate claims.
	DispatchDVRStops(staleStopClaims, logger)
	return sessionID, outcome, nil
}

// ingestTakeoverNodeGuard confirms an incumbent publisher's node has no control connection to any
// replica and holds it off conn_owner while a new node's admission supersedes the session. Real-PG
// tests replace it to stand in for Redis presence.
var ingestTakeoverNodeGuard NodeRetireGuardFunc = NodeRetireGuardLookup

// ingestTakeoverGuard holds the retirement guard for one MintIngestSession call. The guard is
// acquired once per incumbent node and reused across the transaction's retries: a second acquisition
// by the same caller would find its own barrier and read as "held elsewhere".
type ingestTakeoverGuard struct {
	nodeID  string
	release func()
	err     error
}

// absent reports whether nodeID has no control connection, acquiring the guard on first use. Unknown
// presence (err) reads as present, so a partitioned Redis never lets a second publisher displace a
// live one.
func (g *ingestTakeoverGuard) absent(ctx context.Context, nodeID string) bool {
	if g.nodeID != nodeID {
		g.releaseGuard()
		g.nodeID = nodeID
		if ingestTakeoverNodeGuard == nil {
			g.err = errConnOwnerUnavailable
		} else {
			g.release, g.err = ingestTakeoverNodeGuard(ctx, nodeID)
		}
	}
	return g.err == nil && g.release != nil
}

func (g *ingestTakeoverGuard) releaseGuard() {
	if g.release != nil {
		g.release()
	}
	g.nodeID, g.release, g.err = "", nil, nil
}

// DVR command generations Foghorn stamps on DVRStart/DVRStop. A stop's generation is
// strictly higher than a start's, so Helmsman — which applies highest-generation-wins
// with a stop tombstone — rejects a start that a newer stop has already superseded.
// This closes the stop-overtakes-start race: a start that committed status='starting'
// but has not yet sent DVRStart can be superseded by a stop; if the stop reaches
// Helmsman first, the late start is rejected idempotently instead of creating a live
// writer behind a terminal Foghorn row.
const (
	DVRStartCommandGeneration int64 = 1
	DVRStopCommandGeneration  int64 = 2
)

// DVRStartLockKey is the (stream, source node) key startDVR takes a Postgres advisory
// lock on to serialize concurrent starts for the same (stream, source node)
// (duplicate-start prevention). It is NODE-scoped, NOT an ingest-session identity: it
// cannot distinguish a same-node reconnect from the original session. COLON-joined (NOT
// NUL: PostgreSQL text passed to hashtext() rejects 0x00 with "invalid byte sequence for
// encoding UTF8", which would fail EVERY real startDVR at its advisory lock). A hash
// collision between distinct pairs only over-serializes two unrelated starts — never
// incorrect. Length-prefixed so "a:b"+"c" and "a"+"b:c" cannot collide as raw text.
func DVRStartLockKey(internalName, sourceNodeID string) string {
	return strconv.Itoa(len(internalName)) + ":" + internalName + ":" + sourceNodeID
}

// dvrStopQueryer is satisfied by both *sql.DB and *sql.Tx, so a stop can be claimed
// standalone or inside a larger transaction (e.g. atomically with a session end).
type dvrStopQueryer = foghorndb.DBTX

// DVRStopClaim is one durably-claimed stop obligation ready to dispatch.
type DVRStopClaim struct {
	DVRHash       string
	StorageNodeID string
}

const endedSourceDVRWhereSQL = `stream_internal_name = $1 AND dvr_start_dispatch->>'source_node_id' = $2 AND tenant_id::text = $3
		 AND (ingest_generation IS NULL OR NOT EXISTS (
		     SELECT 1 FROM foghorn.ingest_sessions s
		      WHERE s.id = foghorn.artifacts.ingest_generation AND s.ended_at IS NULL))`

// ClaimDVRStops is the DURABLE half of the single claim-before-send DVR-stop primitive
// used by every stop path (StopDVR RPC, STREAM_END backstop, PUSH_INPUT_CLOSE finalizer).
// It transitions every ACTIVE dvr row matched by whereSQL to status='stopping' +
// dvr_start_dispatch.state='stop_pending' — the durable obligation the recovery drain
// re-sends until DVRStopped acks — and returns the claims to dispatch. Two invariants it
// enforces that a bare "send then write status" cannot:
//
//   - claim BEFORE send: the obligation is durable first, so a lost/accepted send is
//     redriven by DVRStartingRecoveryJob instead of vanishing.
//   - active-status guard: a row a fast DVRStopped already moved terminal is NOT
//     re-claimed, so a stop can never overwrite a completed recording back to 'stopping'.
//
// whereSQL is a TRUSTED internal fragment (never user input); its placeholders continue
// from the fixed guard, so its first placeholder is $1. Pass a *sql.Tx as q to claim
// inside a larger transaction; the caller dispatches with DispatchDVRStops AFTER commit.
func ClaimDVRStops(ctx context.Context, q dvrStopQueryer, whereSQL string, args ...interface{}) ([]DVRStopClaim, error) {
	dbq := foghorndb.New(q)
	var claims []DVRStopClaim
	switch whereSQL {
	case `artifact_hash = $1 AND tenant_id = $2`, `artifact_hash = $1 AND tenant_id::text = $2`:
		values, err := dvrStopStringArgs(args, 2)
		if err != nil {
			return nil, err
		}
		rows, err := dbq.ClaimDVRStopByArtifact(ctx, foghorndb.ClaimDVRStopByArtifactParams{ArtifactHash: values[0], TenantID: values[1]})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			claims = append(claims, DVRStopClaim{DVRHash: row.ArtifactHash, StorageNodeID: row.StorageNodeID})
		}
		return claims, nil
	case `ingest_generation = $1::uuid AND tenant_id::text = $2`:
		values, err := dvrStopStringArgs(args, 2)
		if err != nil {
			return nil, err
		}
		rows, err := dbq.ClaimDVRStopsForGeneration(ctx, foghorndb.ClaimDVRStopsForGenerationParams{IngestGeneration: values[0], TenantID: values[1]})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			claims = append(claims, DVRStopClaim{DVRHash: row.ArtifactHash, StorageNodeID: row.StorageNodeID})
		}
		return claims, nil
	case endedSourceDVRWhereSQL:
		values, err := dvrStopStringArgs(args, 3)
		if err != nil {
			return nil, err
		}
		rows, err := dbq.ClaimDVRStopsForEndedSource(ctx, foghorndb.ClaimDVRStopsForEndedSourceParams{StreamInternalName: sql.NullString{String: values[0], Valid: true}, DvrStartDispatch: sql.NullString{String: values[1], Valid: true}, TenantID: values[2]})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			claims = append(claims, DVRStopClaim{DVRHash: row.ArtifactHash, StorageNodeID: row.StorageNodeID})
		}
		return claims, nil
	default:
		return nil, fmt.Errorf("unsupported DVR stop predicate %q", whereSQL)
	}
}

func dvrStopStringArgs(args []interface{}, want int) ([]string, error) {
	if len(args) != want {
		return nil, fmt.Errorf("DVR stop predicate requires %d arguments, got %d", want, len(args))
	}
	values := make([]string, want)
	for i, arg := range args {
		value, ok := arg.(string)
		if !ok {
			return nil, fmt.Errorf("DVR stop argument %d has type %T, want string", i+1, arg)
		}
		values[i] = value
	}
	return values, nil
}

// DispatchDVRStops is the SEND half of the primitive: a best-effort immediate DVRStop per
// claim so a healthy node stops promptly. The obligation is already durable, so a failed
// send is left for the recovery drain — never surfaced as a caller error.
func DispatchDVRStops(claims []DVRStopClaim, logger logging.Logger) {
	for _, c := range claims {
		if c.StorageNodeID == "" {
			continue
		}
		if sendErr := SendDVRStop(c.StorageNodeID, &ipcpb.DVRStopRequest{DvrHash: c.DVRHash, RequestId: c.DVRHash, CommandGeneration: DVRStopCommandGeneration}); sendErr != nil {
			logger.WithError(sendErr).WithFields(logging.Fields{
				"dvr_hash": c.DVRHash,
				"node_id":  c.StorageNodeID,
			}).Info("Immediate DVR stop send failed; recovery drain will re-send (obligation is durable)")
		}
	}
}

// dvrStopClaimTimeout bounds StopDVRForEndedSource's claim.
const dvrStopClaimTimeout = 10 * time.Second

// StopDVRForEndedSource claims the durable stop obligation on the active DVR whose
// recorded source node is endedSourceNodeID for internalName. DVR finalization is
// node-local (keyed on the source node), not stream-wide: a recording belongs to the
// node that produced its source, so it is stopped on that node's STREAM_END
// regardless of current stream ownership (the takeover case where this node is no
// longer the owner and the stream-wide stop would be suppressed).
//
// The claim is one guarded atomic UPDATE (state='stop_pending' + status='stopping',
// re-guarded on active status so a fast DVRStopped is not resurrected), scoped by
// tenant and artifact type; then a best-effort stop is sent and DVRStartingRecoveryJob
// re-sends on failure. A nil DB is an unconfigured/test no-op; missing scope or a
// query failure fails CLOSED (returns an error) so the durable STREAM_END gets a
// retryable negative ack rather than truncating the WAL.
//
// This is the node-keyed BACKSTOP; the precise primary finalizer is
// FinalizeIngestSessionClose on PUSH_INPUT_CLOSE (keyed on the ingest generation). A
// start that committed status='starting' but not yet sent DVRStart, then loses to a stop
// claimed here, no longer creates a live writer behind a terminal row: DVRStart carries a
// command generation below the stop's, so Helmsman rejects the superseded start, and the
// start-redelivery path (DVRStartingRecoveryJob) revalidates against the durable
// ingest_sessions.ended_at before re-dispatching. An early STREAM_END that beats the
// async DVR insert is handled by the close-before-start fence in startDVR
// (ingest_sessions.ended_at) and by DVRIntentRecovery replaying the durable intent.
//
// The claim's UPDATE waits for the recording row while the recording's own ledger batch or
// progress write holds it, each a few round trips to a database leader that may be a region
// away, and it may first open a pool connection. dvrStopClaimTimeout covers that and stays well
// inside the 30 s Helmsman waits for a trigger's answer.
func StopDVRForEndedSource(internalName, tenantID, endedSourceNodeID string, logger logging.Logger) error {
	if db == nil {
		// Not a runtime "database unavailable" (that path is the query failing below,
		// which fails closed): db is wired once at startup and is never nil at runtime.
		// A nil here means an unconfigured/test process with no DB, so there is no DVR
		// state to stop — a genuine no-op, not a swallowed failure.
		return nil
	}
	if internalName == "" || tenantID == "" || endedSourceNodeID == "" {
		return fmt.Errorf("DVR stop missing required scope: internal_name=%q tenant_id=%q source_node=%q", internalName, tenantID, endedSourceNodeID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), dvrStopClaimTimeout)
	defer cancel()

	// Claim every ORPHANED DVR for this (stream, source node), not just the newest. Same-node
	// sessions can OVERLAP now (a reconnect mints a fresh generation while a prior session whose
	// PUSH_INPUT_CLOSE was lost still lingers 'recording'); a LIMIT 1 would leave that older
	// writer running forever. But the fence below is critical: a DVR bound to a STILL-ACTIVE
	// ingest session must NOT be stopped. STREAM_END/vanish for one connection can race a live
	// reconnect that already re-minted a generation and bound its own DVR — stopping ALL DVRs on
	// the node would kill that live recording. So claim only DVRs whose bound ingest_generation
	// is ENDED (its session's ended_at IS NOT NULL) or NULL (legacy/unbound); leave any bound to
	// an active session running. An active direct-pull buffer on the same source
	// node also protects its unbound recording from a delayed end.
	claims, err := ClaimDVRStops(ctx, db,
		endedSourceDVRWhereSQL,
		internalName, endedSourceNodeID, tenantID)
	if err != nil {
		return fmt.Errorf("claim DVR stop obligation for ended source session: %w", err)
	}
	DispatchDVRStops(claims, logger)
	return nil
}

// OpenIngestSessionCluster returns the virtual media cluster an OPEN ingest
// session for this exact publisher connection was admitted into, or "" when the
// connection has no open session.
//
// PUSH_REWRITE consults it BEFORE claiming placement, so an idempotent re-fire
// claims the cluster its session is bound to rather than whatever the node is
// registered in now. Without that, a node reassigned mid-session has its retry
// either refused against the still-live claim in the old cluster, or claiming
// the new one and then finding the session permanently bound to the old — with
// renewal asserting one cluster while the record says another.
//
// Keyed on the mint's own identity — (tenant, node, trigger UUID) — so it reads
// only this tenant's rows. The caller therefore resolves the tenant first, from
// a non-claiming validation, and claims placement only after this returns.
func OpenIngestSessionCluster(ctx context.Context, tenantID, nodeID, triggerUUID string) (string, error) {
	if db == nil || tenantID == "" || nodeID == "" || triggerUUID == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	clusterID, err := foghorndb.New(db).GetOpenIngestSessionCluster(ctx, foghorndb.GetOpenIngestSessionClusterParams{TenantID: tenantID, NodeID: nodeID, StartTriggerUuid: triggerUUID})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("look up open ingest session cluster: %w", err)
	}
	return clusterID, nil
}

// EndIngestSessionsForStreamEnd is the STREAM_END / vanish REAPER: it durably ends every ACTIVE
// ingest session for (tenant, node, stream) whose buffer Mist reported playable strictly BEFORE the
// offline edge's event time, and claims each one's bound DVR stop, in ONE transaction. This makes
// STREAM_END the backstop for a LOST PUSH_INPUT_CLOSE of a generation that went live.
//
// The fence is the playable time, not the start time. Mist's controller fires STREAM_END when it
// counts no session for the stream, which trails the buffer's end by the lingering sessions of that
// lifetime (tens of seconds while live processes wind down). A reconnect admitted in that interval
// starts before the event but has no Mist session yet, so a start-time fence ends a live publisher.
// A generation playable before the event had a session, which must have ended for the event to
// fire. A generation not yet playable at the event, or playable in the same millisecond, stays
// open: its PUSH_INPUT_CLOSE or Helmsman's runtime-absence report ends it if it is gone.
// eventMillis <= 0 (missing X-Trigger-UnixMillis) is a NO-OP. Returns the number of sessions
// ended. Fails closed (error) on a query failure; nil DB is a no-op.
func EndIngestSessionsForStreamEnd(ctx context.Context, tenantID, nodeID, internalName string, eventMillis int64, logger logging.Logger, mode ...IngestMode) (int, error) {
	return endIngestSessionsForBufferEnd(ctx, tenantID, nodeID, internalName, eventMillis, logger, true, mode...)
}

// EndIngestSessionsForSourceAbsence retires the publisher without claiming a
// STREAM_END observation. A later explicit buffer unload emits stream.ended.
func EndIngestSessionsForSourceAbsence(ctx context.Context, tenantID, nodeID, internalName string, eventMillis int64, logger logging.Logger, mode ...IngestMode) (int, error) {
	return endIngestSessionsForBufferEnd(ctx, tenantID, nodeID, internalName, eventMillis, logger, false, mode...)
}

func endIngestSessionsForBufferEnd(ctx context.Context, tenantID, nodeID, internalName string, eventMillis int64, logger logging.Logger, emitEnded bool, mode ...IngestMode) (int, error) {
	if db == nil || eventMillis <= 0 {
		return 0, nil
	}
	if tenantID == "" || nodeID == "" || internalName == "" {
		return 0, fmt.Errorf("stream-end reaper missing scope: tenant=%q node=%q stream=%q", tenantID, nodeID, internalName)
	}
	if len(mode) > 0 && mode[0] == IngestPull {
		return endPullIngestSessionsForBufferEnd(ctx, tenantID, nodeID, internalName, eventMillis, logger, emitEnded)
	}
	playbackID := streamEventPlaybackID(ctx, internalName)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var allClaims []DVRStopClaim
	var endedCount int
	var spared []foghorndb.ListStreamEndSparedIngestSessionsRow
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		allClaims, endedCount, spared = nil, 0, nil
		if err := foghorndb.New(tx).LockIngestStream(ctx, ingestStreamAdvisoryLockKey(tenantID, internalName)); err != nil {
			return err
		}

		endedIDs, scanErr := foghorndb.New(tx).ReapStreamEndIngestSessions(ctx, foghorndb.ReapStreamEndIngestSessionsParams{
			TenantID: tenantID, NodeID: nodeID, StreamInternalName: internalName, EndedAtUnixMillis: sql.NullInt64{Int64: eventMillis, Valid: true},
		})
		if scanErr != nil {
			return fmt.Errorf("reap ingest sessions on stream end: %w", scanErr)
		}
		// Claim each reaped session's bound DVR stop in the SAME transaction, so a lost close can never
		// leave a live writer behind a reaped session.
		for _, ended := range endedIDs {
			claims, claimErr := ClaimDVRStops(ctx, tx, `ingest_generation = $1::uuid AND tenant_id::text = $2`, ended.SessionID, tenantID)
			if claimErr != nil {
				return fmt.Errorf("claim DVR stop for reaped session %s: %w", ended.SessionID, claimErr)
			}
			allClaims = append(allClaims, claims...)
			if idleErr := domainevents.StreamIdle(ctx, tx, tenantID, ended.StreamID, playbackID, ended.SessionID, StreamEndReason(ingestEndedStreamEndReaped)); idleErr != nil {
				return idleErr
			}
		}
		endedCount = len(endedIDs)
		var listErr error
		spared, listErr = foghorndb.New(tx).ListStreamEndSparedIngestSessions(ctx, foghorndb.ListStreamEndSparedIngestSessionsParams{
			TenantID: tenantID, NodeID: nodeID, StreamInternalName: internalName,
		})
		if listErr != nil {
			return fmt.Errorf("list ingest sessions kept open on stream end: %w", listErr)
		}
		if emitEnded {
			return markStreamBufferEndedTx(ctx, tx, tenantID, nodeID, internalName, eventMillis, false, playbackID)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, kept := range spared {
		fields := logging.Fields{
			"internal_name": internalName, "node_id": nodeID, "ingest_generation": kept.SessionID,
			"connector_pid": kept.ConnectorPid, "started_at_unix_millis": kept.StartedAtUnixMillis,
			"end_event_unix_millis": eventMillis,
		}
		if kept.PlayableAtUnixMillis.Valid {
			fields["playable_at_unix_millis"] = kept.PlayableAtUnixMillis.Int64
		}
		logger.WithFields(fields).Info("Stream end left an ingest generation open: its buffer was not playable before the end event, so the end cannot belong to it")
	}
	DispatchDVRStops(allClaims, logger)
	return endedCount, nil
}

// EndExactMissingIngestSession retires only the admitted runtime identity that
// Helmsman's authoritative Mist inventory proved absent. The stream lock orders
// it against a same-name replacement; a replacement generation remains open and
// causes the subsequent offline fence to suppress every stream-wide effect.
func EndExactMissingIngestSession(ctx context.Context, tenantID, nodeID, internalName, generation string, connectorPID, eventMillis int64, logger logging.Logger) (bool, error) {
	if db == nil {
		return false, errors.New("runtime-absence reaper requires the durable session store")
	}
	if tenantID == "" || nodeID == "" || internalName == "" || generation == "" || connectorPID <= 0 || eventMillis <= 0 {
		return false, fmt.Errorf("runtime-absence reaper missing identity: tenant=%q node=%q stream=%q generation=%q pid=%d event_millis=%d", tenantID, nodeID, internalName, generation, connectorPID, eventMillis)
	}
	playbackID := streamEventPlaybackID(ctx, internalName)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var claims []DVRStopClaim
	var reaped bool
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		claims, reaped = nil, false
		q := foghorndb.New(tx)
		if lockErr := q.LockIngestStream(ctx, ingestStreamAdvisoryLockKey(tenantID, internalName)); lockErr != nil {
			return fmt.Errorf("lock runtime-absence reaper: %w", lockErr)
		}
		ended, err := q.ReapExactMissingIngestSession(ctx, foghorndb.ReapExactMissingIngestSessionParams{
			EndedAtUnixMillis: sql.NullInt64{Int64: eventMillis, Valid: true}, TenantID: tenantID,
			NodeID: nodeID, StreamInternalName: internalName, Generation: generation, ConnectorPid: connectorPID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reap exact missing ingest session: %w", err)
		}
		claims, err = ClaimDVRStops(ctx, tx, `ingest_generation = $1::uuid AND tenant_id::text = $2`, ended.SessionID, tenantID)
		if err != nil {
			return fmt.Errorf("claim DVR stop for missing runtime %s: %w", ended.SessionID, err)
		}
		if idleErr := domainevents.StreamIdle(ctx, tx, tenantID, ended.StreamID, playbackID, ended.SessionID, StreamEndReason(ingestEndedRuntimeAbsent)); idleErr != nil {
			return idleErr
		}
		reaped = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if !reaped {
		return false, nil
	}
	DispatchDVRStops(claims, logger)
	return true, nil
}

// FenceOfflineBackstop serializes a session-agnostic offline edge with admission. Under the shared
// stream advisory lock it suppresses the edge when any ingest session remains open; otherwise it
// allocates an ordered source revision and persists the requested offline effects in the same
// transaction. The immediate inactive projection updates routing, while the durable worker retries
// all external effects under this lock. Errors fail closed.
func FenceOfflineBackstop(ctx context.Context, registry *StreamRegistry, tenantID, nodeID, internalName string, intent OfflineEffectIntent) (bool, int64, error) {
	if registry == nil {
		return false, 0, nil
	}
	// Retain the source generation on the inactive projection for identity and diagnostics.
	generation, active, ok := registry.SourceGenerationSnapshot(internalName, nodeID)

	if db == nil {
		return false, 0, fmt.Errorf("offline fence requires the durable session store")
	}
	_ = active
	_ = ok
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(internalName) == "" || strings.TrimSpace(nodeID) == "" {
		return false, 0, fmt.Errorf("offline fence missing scope: tenant=%q stream=%q", tenantID, internalName)
	}

	var hasActive bool
	var rev int64
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		hasActive, rev = false, 0
		q := foghorndb.New(tx)
		if lockErr := q.LockIngestStream(ctx, ingestStreamAdvisoryLockKey(tenantID, internalName)); lockErr != nil {
			return fmt.Errorf("acquire offline-fence stream lock: %w", lockErr)
		}
		var probeErr error
		hasActive, probeErr = q.HasActiveStreamIngestSession(ctx, foghorndb.HasActiveStreamIngestSessionParams{TenantID: tenantID, StreamInternalName: internalName})
		if probeErr != nil {
			return fmt.Errorf("offline-fence active probe: %w", probeErr)
		}
		if hasActive {
			return nil
		}
		var revErr error
		rev, revErr = nextSourceRevision(ctx, tx, tenantID, internalName)
		if revErr != nil {
			return revErr
		}
		if enqueueErr := enqueueOfflineEffectTx(ctx, tx, tenantID, internalName, nodeID, generation, rev, intent); enqueueErr != nil {
			return enqueueErr
		}
		return nil
	})
	if err != nil {
		return false, 0, err
	}
	if hasActive {
		return false, 0, nil
	}
	// Publish the source-ownership transition immediately for routing. The durable effect row remains
	// the retry boundary: a Redis failure is returned to durable trigger callers, and the worker later
	// replays the same revision. A reconnect admitted after this transaction receives a higher revision,
	// so Redis rejects this inactive publish if it arrives late.
	applied, publishErr := registry.PublishSourceInactive(internalName, nodeID, generation, rev)
	if publishErr != nil {
		return false, rev, fmt.Errorf("publish offline source projection: %w", publishErr)
	}
	if !applied {
		return false, rev, nil
	}
	return true, rev, nil
}

// ProjectSourceIfCurrent allocates the DB winner's revision and publishes it only while generation
// remains the active session under the stream advisory lock. applied=false means the generation ended
// before projection; callers must deny it without admission side effects. The prior owner is returned
// only for an applied projection and is the node that must be drained. DB, lock, and Redis failures
// fail closed and durably retire a still-pending session.
func ProjectSourceIfCurrent(ctx context.Context, registry *StreamRegistry, tenantID, nodeID, internalName string, connectorPID int64, triggerUUID, generation string, intent AdmissionEffectIntent, source ...PublisherRuntimeBinding) (applied bool, resumed bool, err error) {
	if registry == nil {
		return false, false, nil
	}
	if db == nil {
		return false, false, fmt.Errorf("project-if-current requires the durable session store")
	}
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(internalName) == "" || strings.TrimSpace(generation) == "" {
		return false, false, fmt.Errorf("project-if-current missing scope: tenant=%q stream=%q generation=%q", tenantID, internalName, generation)
	}
	var isCurrent bool
	var revision sql.NullInt64
	var projectionState string
	var rev int64
	err = database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		isCurrent, revision, projectionState, rev = false, sql.NullInt64{}, "", 0
		q := foghorndb.New(tx)
		if lockErr := q.LockIngestStream(ctx, ingestStreamAdvisoryLockKey(tenantID, internalName)); lockErr != nil {
			return fmt.Errorf("acquire project-if-current stream lock: %w", lockErr)
		}
		probe, probeErr := q.ProbeCurrentSourceProjection(ctx, foghorndb.ProbeCurrentSourceProjectionParams{TenantID: tenantID, StreamInternalName: internalName, Generation: generation})
		if probeErr != nil {
			return fmt.Errorf("project-if-current active-session probe: %w", probeErr)
		}
		isCurrent, revision, projectionState = probe.IsCurrent, probe.SourceRevision, probe.ProjectionState
		if !isCurrent {
			return nil
		}
		if projectionState == "active" {
			// An active row must carry the revision the CAS accepted; its absence is an invariant
			// violation, not a resumable state — fail closed.
			if !revision.Valid || revision.Int64 <= 0 {
				return fmt.Errorf("resumed projection %s has no persisted source revision (invariant violation)", generation)
			}
			return nil
		}
		// Draw the monotonic source revision UNDER the lock, so this projection orders strictly after any
		// prior transition for the stream and a stale replica's write cannot make old ownership look newer.
		rev = revision.Int64
		if !revision.Valid || rev <= 0 {
			var revErr error
			rev, revErr = nextSourceRevision(ctx, tx, tenantID, internalName)
			if revErr != nil {
				return revErr
			}
			if updateErr := q.PersistSourceProjectionRevision(ctx, foghorndb.PersistSourceProjectionRevisionParams{Generation: generation, SourceRevision: sql.NullInt64{Int64: rev, Valid: true}}); updateErr != nil {
				return fmt.Errorf("persist source projection revision: %w", updateErr)
			}
		}
		return nil
	})
	if err != nil {
		return false, false, err
	}
	if !isCurrent {
		// This session ended (its own close won) or was superseded by a newer admission while this
		// projection was delayed — drop it, and signal the caller to DENY (no side effects).
		return false, false, nil
	}
	if projectionState == "active" {
		// A RESUMED projection: this exact generation already crossed the shared CAS and was durably
		// confirmed — this call is a blocking-trigger retry whose first response was lost (or a
		// replica re-handling the trigger). The once-only admission effects are owed by the durable
		// obligation inserted with the confirmation (applied by the admission-effects worker), so
		// the caller has nothing to re-run or skip here.
		// Re-assert the registry projection at the persisted revision so a cache-cold replica repairs
		// its local view (the equal-revision CAS is idempotent for the exact same identity). The
		// result is CHECKED, not assumed. A strictly newer shared watermark while this DB generation
		// remains current is cache divergence, so the repair path below advances durable authority and
		// republishes above that watermark. An error leaves shared state unknown and fails closed.
		_, _, projected, republishErr := registry.projectSourceWithPriorGenerationContext(ctx, internalName, nodeID, connectorPID, triggerUUID, generation, revision.Int64, source...)
		if republishErr != nil {
			return false, false, fmt.Errorf("resumed projection re-publish: %w", republishErr)
		}
		if !projected {
			repaired, repairErr := repairResumedSourceProjection(ctx, registry, tenantID, nodeID, internalName, connectorPID, triggerUUID, generation, source...)
			// The durable generation was already active before repair began. Surface
			// that fact even when shared projection repair fails, so the caller never
			// runs pending-session cleanup against established authority.
			return repaired, true, repairErr
		}
		return true, true, nil
	}
	prior, priorGeneration, projected, projectErr := registry.projectSourceWithPriorGenerationContext(ctx, internalName, nodeID, connectorPID, triggerUUID, generation, rev, source...)
	if projectErr != nil {
		cause := fmt.Errorf("publish source projection: %w", projectErr)
		return false, false, errors.Join(cause, abortPendingSourceProjection(ctx, tenantID, internalName, generation, 0))
	}
	if !projected {
		cause := fmt.Errorf("source projection revision %d lost the shared CAS", rev)
		return false, false, errors.Join(cause, abortPendingSourceProjection(ctx, tenantID, internalName, generation, 0))
	}
	// Confirm the projection AND persist the once-only admission-effect obligation ATOMICALLY: the
	// obligation (push-target activation, prior-owner drain from the CAS result, federation live
	// broadcast) exists if and only if this generation was confirmed, so a crash at ANY later point
	// cannot lose the effects (the admission-effects worker applies them under the stream lock) and
	// a trigger retry cannot duplicate them (one obligation per generation).
	confirmErr := database.WithRetryablePostgresTx(ctx, db, nil, func(confirmTx *sql.Tx) error {
		marked, markErr := foghorndb.New(confirmTx).ConfirmSourceProjection(ctx, foghorndb.ConfirmSourceProjectionParams{
			Generation: generation, TenantID: tenantID, StreamInternalName: internalName, SourceRevision: sql.NullInt64{Int64: rev, Valid: true},
		})
		if markErr != nil {
			return fmt.Errorf("confirm source projection: %w", markErr)
		}
		if marked != 1 {
			return fmt.Errorf("source session ended before projection confirmation")
		}
		if enqueueErr := enqueueAdmissionEffectTx(ctx, confirmTx, tenantID, internalName, nodeID, generation, rev, prior, priorGeneration, intent); enqueueErr != nil {
			return fmt.Errorf("enqueue admission effects: %w", enqueueErr)
		}
		return nil
	})
	if confirmErr != nil {
		// The helper has rolled back the confirmation row lock before cleanup retires the same
		// generation in a new transaction; keeping it open would self-deadlock.
		//
		// An error here does not prove the confirmation is absent: a deadline that expires while
		// COMMIT is in flight reports failure for a transaction the server committed. The caller
		// denies this push, so a committed confirmation would leave an active session with no
		// publisher, renewing the stream's placement claim and refusing every later publisher as a
		// duplicate. The cleanup therefore also ends the generation when it is active at the
		// revision this call confirmed.
		return false, false, errors.Join(confirmErr, abortPendingSourceProjection(ctx, tenantID, internalName, generation, rev))
	}
	return true, false, nil
}

// repairResumedSourceProjection resolves the only valid source of truth after
// an active DB generation loses Redis's revision CAS: the stream-locked DB row.
// It reads the watermark under the stream lock, releases that transaction,
// allocates above the watermark, then reacquires and revalidates the stream
// before advancing the session and its once-only effect fence together. The
// allocator lock and Redis I/O therefore never overlap, and a genuine stream
// transition in the intentional unlock window is detected before mutation.
func repairResumedSourceProjection(ctx context.Context, registry *StreamRegistry, tenantID, nodeID, internalName string, connectorPID int64, triggerUUID, generation string, source ...publisherSourceIdentity) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("resumed source repair deadline: %w", err)
		}
		var expectedRevision int64
		// Release the stream lock before advancing the per-stream repair counter. A
		// concurrent transition may be waiting for this same stream lock; retaining
		// both would create a cross-connection lock inversion. The shared
		// watermark is also read after this rollback: Redis must not extend the
		// lifetime of the database transaction that serializes publisher state.
		err := database.WithRetryablePostgresRollbackTx(ctx, db, nil, func(tx *sql.Tx) error {
			expectedRevision = 0
			q := foghorndb.New(tx)
			if lockErr := q.LockIngestStream(ctx, ingestStreamAdvisoryLockKey(tenantID, internalName)); lockErr != nil {
				return fmt.Errorf("lock resumed source repair: %w", lockErr)
			}
			probe, probeErr := q.ProbeCurrentSourceProjection(ctx, foghorndb.ProbeCurrentSourceProjectionParams{
				TenantID: tenantID, StreamInternalName: internalName, Generation: generation,
			})
			if probeErr != nil {
				return fmt.Errorf("probe resumed source repair: %w", probeErr)
			}
			if probe.IsCurrent && probe.ProjectionState == "active" && probe.SourceRevision.Valid && probe.SourceRevision.Int64 > 0 {
				expectedRevision = probe.SourceRevision.Int64
			}
			return nil
		})
		if err != nil {
			return false, err
		}
		if expectedRevision <= 0 {
			return false, nil
		}
		sharedRevision, sharedErr := registry.sharedSourceRevision(ctx, internalName)
		if sharedErr != nil {
			return false, fmt.Errorf("read resumed source watermark: %w", sharedErr)
		}
		minimumRevision := max(sharedRevision, expectedRevision)
		newRevision, revisionErr := foghorndb.AllocateSourceProjectionRevisionAfter(ctx, db, tenantID, internalName, minimumRevision)
		if revisionErr != nil {
			return false, fmt.Errorf("allocate resumed source repair revision: %w", revisionErr)
		}
		// A serialization failure or deadlock aborts the apply transaction, including one reported
		// by COMMIT after the shared CAS already accepted newRevision. Each replay revalidates the
		// stream from the database and re-runs the CAS at the same newRevision for the same
		// publisher identity, which the registry accepts as the same transition, so a replay neither
		// draws another revision nor publishes a different owner.
		var outcome resumedRepairOutcome
		applyErr := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 0, func() error {
			var attemptErr error
			outcome, attemptErr = applyResumedSourceRepair(ctx, registry, tenantID, nodeID, internalName, connectorPID, triggerUUID, generation, expectedRevision, newRevision, source...)
			return attemptErr
		})
		if applyErr != nil {
			return false, applyErr
		}
		switch outcome {
		case resumedRepairApplied:
			return true, nil
		case resumedRepairNotCurrent:
			return false, nil
		}
	}
}

// resumedRepairOutcome is what one apply attempt of repairResumedSourceProjection decided.
type resumedRepairOutcome int

const (
	// resumedRepairRestart: the stream moved since the watermark was read; start over from it.
	resumedRepairRestart resumedRepairOutcome = iota
	// resumedRepairNotCurrent: the generation is no longer the stream's active session.
	resumedRepairNotCurrent
	// resumedRepairApplied: the session, its effect fence, and the shared projection carry newRevision.
	resumedRepairApplied
)

// applyResumedSourceRepair advances generation from expectedRevision to newRevision under the stream
// lock and publishes newRevision through the shared CAS before committing. The transaction has no
// effect outside the database and the registry CAS; the CAS is idempotent for the same identity at
// the same revision, so the attempt can be replayed.
func applyResumedSourceRepair(ctx context.Context, registry *StreamRegistry, tenantID, nodeID, internalName string, connectorPID int64, triggerUUID, generation string, expectedRevision, newRevision int64, source ...publisherSourceIdentity) (resumedRepairOutcome, error) {
	// Raw transaction: the stream lock must stay held across the Redis ProjectSource CAS below, which runs between statements and COMMIT; the caller replays the whole attempt.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return resumedRepairRestart, fmt.Errorf("begin resumed source repair apply: %w", err)
	}
	q := foghorndb.New(tx)
	if err = q.LockIngestStream(ctx, ingestStreamAdvisoryLockKey(tenantID, internalName)); err != nil {
		rollbackQuiet(tx)
		return resumedRepairRestart, fmt.Errorf("lock resumed source repair apply: %w", err)
	}
	probe, probeErr := q.ProbeCurrentSourceProjection(ctx, foghorndb.ProbeCurrentSourceProjectionParams{
		TenantID: tenantID, StreamInternalName: internalName, Generation: generation,
	})
	if probeErr != nil {
		rollbackQuiet(tx)
		return resumedRepairRestart, fmt.Errorf("revalidate resumed source repair: %w", probeErr)
	}
	if !probe.IsCurrent || probe.ProjectionState != "active" || !probe.SourceRevision.Valid || probe.SourceRevision.Int64 <= 0 {
		rollbackQuiet(tx)
		return resumedRepairNotCurrent, nil
	}
	if probe.SourceRevision.Int64 != expectedRevision {
		rollbackQuiet(tx)
		return resumedRepairRestart, nil
	}
	advanced, advanceErr := q.AdvanceActiveSourceProjectionRevision(ctx, foghorndb.AdvanceActiveSourceProjectionRevisionParams{
		NewRevision: sql.NullInt64{Int64: newRevision, Valid: true}, Generation: generation,
		TenantID: tenantID, StreamInternalName: internalName,
		PreviousRevision: probe.SourceRevision,
	})
	if advanceErr != nil {
		rollbackQuiet(tx)
		return resumedRepairRestart, fmt.Errorf("advance resumed source revision: %w", advanceErr)
	}
	if advanced != 1 {
		rollbackQuiet(tx)
		return resumedRepairRestart, nil
	}
	effectAdvanced, effectErr := q.AdvanceAdmissionEffectSourceRevision(ctx, foghorndb.AdvanceAdmissionEffectSourceRevisionParams{
		NewRevision: newRevision, Generation: generation, TenantID: tenantID,
		StreamInternalName: internalName, PreviousRevision: probe.SourceRevision.Int64,
	})
	if effectErr != nil {
		rollbackQuiet(tx)
		return resumedRepairRestart, fmt.Errorf("advance resumed admission-effect revision: %w", effectErr)
	}
	if effectAdvanced != 1 {
		effectRevision, lookupErr := q.GetAdmissionEffectSourceRevision(ctx, foghorndb.GetAdmissionEffectSourceRevisionParams{
			Generation: generation, TenantID: tenantID, StreamInternalName: internalName,
		})
		switch {
		case errors.Is(lookupErr, sql.ErrNoRows):
			// Terminal effect rows are retention data, not active source authority. Once every
			// owed leg has settled they may be purged while the ingest session remains active;
			// repairing that session must not manufacture a new effect or reject its publisher.
		case lookupErr != nil:
			rollbackQuiet(tx)
			return resumedRepairRestart, fmt.Errorf("inspect resumed admission-effect revision: %w", lookupErr)
		default:
			rollbackQuiet(tx)
			return resumedRepairRestart, fmt.Errorf("advance resumed admission-effect revision: generation %s has revision %d, expected %d", generation, effectRevision, probe.SourceRevision.Int64)
		}
	}
	// Keep the per-stream advisory lock through the shared CAS. Concurrent
	// retries for this generation cannot overtake one another in the
	// commit-to-publish gap. A rejected write rolls back the stream state, but
	// never the already-issued cell-wide fencing token.
	_, _, projected, projectErr := registry.projectSourceWithPriorGenerationContext(ctx, internalName, nodeID, connectorPID, triggerUUID, generation, newRevision, source...)
	if projectErr != nil {
		rollbackQuiet(tx)
		return resumedRepairRestart, fmt.Errorf("publish resumed source repair: %w", projectErr)
	}
	if !projected {
		rollbackQuiet(tx)
		return resumedRepairRestart, nil
	}
	if err := tx.Commit(); err != nil {
		return resumedRepairRestart, fmt.Errorf("commit resumed source repair: %w", err)
	}
	return resumedRepairApplied, nil
}

// sourceProjectionCleanupTimeout bounds the cleanup of a denied admission. The cleanup runs on a
// context detached from the admission's cancellation: the failures it follows are often that
// admission's deadline expiring, and a cleanup inheriting the expired deadline would fail before
// reaching the database.
const sourceProjectionCleanupTimeout = 3 * time.Second

// abortPendingSourceProjection releases stream authority after a projection that could not be
// confirmed. The session end and inactive projection intent commit together under the stream lock,
// so a denied PUSH_REWRITE cannot leave an open row blocking later publishers. A pending generation
// is always ended; confirmedRevision > 0 also ends the generation when it is active at exactly that
// revision, which is a confirmation committed by the denied admission itself. Ending an active
// generation also queues the offline broadcast, since its admission obligation may already have
// announced it live.
func abortPendingSourceProjection(ctx context.Context, tenantID, internalName, generation string, confirmedRevision int64) error {
	if db == nil {
		return errors.New("abort pending source projection: no database configured")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sourceProjectionCleanupTimeout)
	defer cancel()
	confirmed := sql.NullInt64{Int64: confirmedRevision, Valid: confirmedRevision > 0}
	playbackID := streamEventPlaybackID(ctx, internalName)
	return database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		q := foghorndb.New(tx)
		if lockErr := q.LockIngestStream(ctx, ingestStreamAdvisoryLockKey(tenantID, internalName)); lockErr != nil {
			return fmt.Errorf("lock abort pending source projection: %w", lockErr)
		}
		aborted, err := q.AbortPendingSourceProjection(ctx, foghorndb.AbortPendingSourceProjectionParams{
			Generation: generation, TenantID: tenantID, StreamInternalName: internalName, ConfirmedRevision: confirmed,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("end pending source projection: %w", err)
		}
		if idleErr := domainevents.StreamIdle(ctx, tx, tenantID, aborted.StreamID, playbackID, generation, StreamEndReason(ingestEndedProjectionFailed)); idleErr != nil {
			return idleErr
		}
		revision, err := nextSourceRevision(ctx, tx, tenantID, internalName)
		if err != nil {
			return err
		}
		intent := OfflineEffectIntent{BroadcastOffline: aborted.ProjectionState == "active"}
		return enqueueOfflineEffectTx(ctx, tx, tenantID, internalName, aborted.NodeID, generation, revision, intent)
	})
}

// AbortPendingIngestSession releases a durable admission that could not pass a post-mint gate.
// The database row is the single-publisher authority, so callers must end it before returning a
// denial or it would strand the stream behind a pending session.
func AbortPendingIngestSession(ctx context.Context, tenantID, internalName, generation string) error {
	return abortPendingSourceProjection(ctx, tenantID, internalName, generation, 0)
}

// nextSourceRevision advances the counter at the same tenant/stream key where
// source authority is compared. The caller already holds that stream's lock.
func nextSourceRevision(ctx context.Context, tx *sql.Tx, tenantID, internalName string) (int64, error) {
	rev, err := foghorndb.New(tx).NextSourceProjectionRevision(ctx, foghorndb.NextSourceProjectionRevisionParams{
		TenantID: tenantID, StreamInternalName: internalName,
	})
	if err != nil {
		return 0, fmt.Errorf("draw source projection revision: %w", err)
	}
	return rev, nil
}

// CloseFinalization is the durable result of FinalizeIngestSessionClose.
type CloseFinalization struct {
	// EndedSessionID is the session this close ended, or "" when the close was fenced
	// (an older event than the active session's start under PID reuse) or the session
	// was already ended. "" means nothing was finalized.
	EndedSessionID string
	// ClaimToken / ClusterID are the placement claim the ended session held: the
	// publisher connection that owns it and the cluster it was admitted into.
	// The release matches on both, so a close cannot clear a claim that is not
	// this session's.
	ClaimToken string
	ClusterID  string
}

// FinalizeIngestSessionClose ends the exact ingest generation and queues its source-offline
// effects in one stream-locked transaction; an uncommitted close is retried from Helmsman's
// trigger WAL.
//
// The close does not stop the session's recording. Mist keeps a live push buffer for its
// resume window after the publisher leaves, and the recording push keeps writing it: a
// publisher that reconnects to the same buffer continues the same recording (StartDVR
// rebinds it to the new generation, AdoptResumedDVR). When nobody reconnects, Mist unloads
// the buffer, which ends the push; Helmsman reports the finished recording (DVRStopped) and
// FinalizeDVR settles it. The buffer unload also fires STREAM_END, whose node-keyed
// StopDVRForEndedSource claims any recording still bound to an ended generation, so a lost
// completion report cannot strand a writer.
//
// The event-time fence (started_at_unix_millis <= closeMillis) leaves a newer same-node
// session intact when the OS reused the connector PID; a fenced or already-ended close
// ends nothing, claims nothing, and returns an empty result (idempotent).
func FinalizeIngestSessionClose(ctx context.Context, tenantID, nodeID string, connectorPID, closeMillis int64, internalName string, logger logging.Logger) (CloseFinalization, error) {
	var res CloseFinalization
	if db == nil {
		return res, errors.New("ingest session close cannot be finalized: no database configured")
	}
	if tenantID == "" || nodeID == "" || connectorPID <= 0 || closeMillis <= 0 || internalName == "" {
		// Fail closed on a malformed close. Mist supplies X-PID and X-Trigger-UnixMillis on
		// every trigger, so a missing PID or event time is a malformed/non-Mist close — and a
		// zero event time cannot be fenced against PID reuse. The stream name scopes the
		// session end (a PID maps to one stream). Reject rather than finalize unfenced or
		// cross-stream (the caller surfaces this as a retryable NACK).
		return res, fmt.Errorf("ingest session close missing required identity: tenant=%q node=%q pid=%d close_millis=%d stream=%q", tenantID, nodeID, connectorPID, closeMillis, internalName)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	playbackID := streamEventPlaybackID(ctx, internalName)
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		res = CloseFinalization{}
		// Serialize against CreateIngestSession on the SAME (tenant, stream) lock so a close-before-insert
		// is ordered: either this close's tombstone commits before the mint reads it (the mint then denies
		// the dead connector), or the mint commits first and the UPDATE below ends the row it created.
		q := foghorndb.New(tx)
		if lockErr := q.LockIngestStream(ctx, ingestStreamAdvisoryLockKey(tenantID, internalName)); lockErr != nil {
			return fmt.Errorf("acquire ingest-close stream lock: %w", lockErr)
		}
		ended, endErr := q.CloseIngestSession(ctx, foghorndb.CloseIngestSessionParams{
			TenantID: tenantID, NodeID: nodeID, ConnectorPid: connectorPID,
			CloseUnixMillis: sql.NullInt64{Int64: closeMillis, Valid: true}, StreamInternalName: internalName,
		})
		if errors.Is(endErr, sql.ErrNoRows) {
			// No active session to end — either a duplicate / already-ended / event-time-fenced close, OR
			// this close arrived BEFORE its own PUSH_REWRITE could mint the session (concurrent trigger
			// dispatch + WAL redelivery). Record a durable tombstone so CreateIngestSession denies the late
			// rewrite instead of resurrecting a dead publisher as an active session. Harmless when the close
			// was merely a duplicate: a genuine reconnect starts AFTER this close's event time and so is not
			// blocked, and the reaper sweeps the tombstone on a TTL.
			if insErr := q.InsertIngestCloseTombstone(ctx, foghorndb.InsertIngestCloseTombstoneParams{
				TenantID: tenantID, NodeID: nodeID, ConnectorPid: connectorPID, StreamInternalName: internalName, CloseUnixMillis: closeMillis,
			}); insErr != nil {
				return fmt.Errorf("record ingest close tombstone: %w", insErr)
			}
			return nil
		}
		if endErr != nil {
			return fmt.Errorf("end ingest session on close: %w", endErr)
		}
		res.EndedSessionID = ended.ID
		res.ClaimToken = ended.StartTriggerUuid
		res.ClusterID = ended.ClusterID
		if idleErr := domainevents.StreamIdle(ctx, tx, tenantID, ended.StreamID, playbackID, ended.ID, StreamEndReason(ingestEndedPushInputClose)); idleErr != nil {
			return idleErr
		}
		revision, revisionErr := nextSourceRevision(ctx, tx, tenantID, internalName)
		if revisionErr != nil {
			return revisionErr
		}
		if enqueueErr := enqueueOfflineEffectTx(ctx, tx, tenantID, internalName, nodeID, ended.ID, revision, OfflineEffectIntent{
			SetNodeOffline: true, TeardownStream: true, BroadcastOffline: true,
		}); enqueueErr != nil {
			return enqueueErr
		}
		return nil
	})
	if err != nil {
		return CloseFinalization{}, err
	}
	return res, nil
}

// UnstartedDVRIntent is an active ingest session whose durable DVR intent has not yet
// produced a bound recording — the crash-recovery seed for a record:true stream.
type UnstartedDVRIntent struct {
	SessionID    string
	TenantID     string
	InternalName string
	NodeID       string
	Intent       []byte
	Attempts     int // post-claim attempt count (informational; there is no cap — transient failures retry while active)
}

// DVRIntentLeaseDuration is how long a claimed intent is leased to one replica. It doubles
// as retry backoff: a transiently-failing intent is not re-claimed until the lease expires.
// There is NO attempt cap: a transient StartDVR failure retries for as long as the session is
// active (ClaimUnstartedDVRIntents selects ended_at IS NULL only), so a recoverable outage never
// permanently abandons a required recording. Only a structurally-invalid (undecodable) intent is
// moved to the terminal dvr_intent_error state.
const DVRIntentLeaseDuration = 5 * time.Minute

// ClaimUnstartedDVRIntents ATOMICALLY claims (leases + counts) active sessions carrying a DVR
// intent that have no bound DVR artifact, are not terminally errored, are older than the grace,
// and whose lease has expired. The lease makes it HA-safe (a
// concurrent Foghorn replica claiming the same row is excluded until the lease lapses) and is
// the retry backoff. Returns the claimed rows (with post-increment attempt count) for the
// caller to replay. DVRIntentRecovery replays StartDVR for each so a crash between the
// synchronous intent persist and the async StartDVR insert cannot drop a recording.
func ClaimUnstartedDVRIntents(ctx context.Context, olderThan time.Duration, limit int) ([]UnstartedDVRIntent, error) {
	if db == nil {
		return nil, nil
	}
	// Selection bounds the retry to LIVE work: only intents for a session that is still active
	// (ended_at IS NULL) with no terminal error and no bound DVR artifact yet, off-lease and past
	// the grace. There is no attempt-cap filter — transient StartDVR failures retry under the lease
	// for as long as the session is active (a recoverable outage must not permanently abandon a
	// recording); once the stream ends, ended_at drops the row from the scan. dvr_intent_attempts is
	// informational (it grows in a persistent-failure loop, bounded in RATE by the lease).
	return claimDVRIntents(ctx, foghorndb.ClaimUnstartedDVRIntentsParams{
		GraceSeconds: int64(olderThan / time.Second), BatchLimit: int32(limit),
	})
}

// ClaimDVRIntentForSession claims the DVR intent of one live session with no grace, for a
// session known to be unrecorded now: the fast path already ran and its recording ended.
// The lease is the same as the recovery scan's, so the two never replay it together.
func ClaimDVRIntentForSession(ctx context.Context, sessionID string) ([]UnstartedDVRIntent, error) {
	if db == nil {
		return nil, nil
	}
	return claimDVRIntents(ctx, foghorndb.ClaimUnstartedDVRIntentsParams{
		SessionID: sql.NullString{String: sessionID, Valid: true}, BatchLimit: 1,
	})
}

func claimDVRIntents(ctx context.Context, params foghorndb.ClaimUnstartedDVRIntentsParams) ([]UnstartedDVRIntent, error) {
	params.LeaseSeconds = int64(DVRIntentLeaseDuration / time.Second)
	rows, err := foghorndb.New(db).ClaimUnstartedDVRIntents(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("claim unstarted DVR intents: %w", err)
	}
	out := make([]UnstartedDVRIntent, len(rows))
	for i, row := range rows {
		out[i] = UnstartedDVRIntent{SessionID: row.ID, TenantID: row.TenantID, InternalName: row.StreamInternalName,
			NodeID: row.NodeID, Intent: []byte(row.DvrIntent), Attempts: int(row.DvrIntentAttempts)}
	}
	return out, nil
}

// FailDVRIntent records an EXPLICIT terminal error on a session's DVR intent so it is never
// re-claimed and the abandonment is operator-visible — used ONLY for a permanently-undecodable
// (structurally invalid) payload. Transient StartDVR failures are NOT terminalized here; they
// retry under the lease while the session stays active.
func FailDVRIntent(ctx context.Context, tenantID, sessionID, reason string) error {
	if db == nil {
		return nil
	}
	if err := foghorndb.New(db).FailDVRIntent(ctx, foghorndb.FailDVRIntentParams{
		SessionID: sessionID, TenantID: tenantID, DvrIntentError: sql.NullString{String: reason, Valid: true},
	}); err != nil {
		return fmt.Errorf("record DVR intent terminal error: %w", err)
	}
	return nil
}

// ServiceRegistrar is a function that registers additional gRPC services
type ServiceRegistrar func(srv *grpc.Server)

// GRPCServerConfig contains configuration for building the Foghorn control gRPC
// servers. The control plane is split into two listeners sharing one process:
//
//   - Internal: internal-CA leaf only, serves `foghorn.internal`. Audience is
//     mesh-only service traffic: Foghorn control APIs, federation, and HA relay.
//     Wire those registrars via InternalRegistrars.
//
//   - External: Navigator-backed ACME wildcards only. Audience is public edge
//     traffic: Helmsman control and edge bootstrap. Do not register service
//     control APIs here.
type GRPCServerConfig struct {
	InternalBindAddr     string
	ExternalBindAddr     string
	Logger               logging.Logger
	ServiceToken         string
	ServiceTokenAccepted string
	JWTSecret            string
	// ValidateSession refuses a signed-out user session on the methods that
	// accept a user JWT.
	ValidateSession    func(context.Context, string) error
	MetadataPolicy     middleware.ServiceTokenMetadataPolicy
	InternalRegistrars []ServiceRegistrar
}

// BuildInternalGRPCServer constructs the internal-CA control gRPC server
// without binding a port. It serves `foghorn.internal` and registers mesh-only
// control services via InternalRegistrars plus health + reflection; no
// HelmsmanControl and no EdgeProvisioning, which are public edge APIs. With
// file-based TLS configured it waits up to two minutes, or until ctx ends, for
// the certificate and key files.
func BuildInternalGRPCServer(ctx context.Context, cfg GRPCServerConfig) (*grpc.Server, error) {
	settings := appconfig.Current()
	certFile := settings.CertPath
	keyFile := settings.KeyPath

	var opts []grpc.ServerOption
	if certFile != "" || keyFile != "" {
		// Peer Foghorns present their own internal leaf so federation can bind
		// a PeerChannel to the cell it claims; every other caller of this
		// listener (Commodore, the HA relay, health) still connects without one.
		tlsCfg := grpcutil.ServerTLSConfig{CertFile: certFile, KeyFile: keyFile, RequestClientCert: true}
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		if err := grpcutil.WaitForServerTLSFiles(waitCtx, tlsCfg, cfg.Logger); err != nil {
			return nil, fmt.Errorf("timed out waiting for file-based gRPC TLS: %w", err)
		}
		serverOpt, err := grpcutil.ServerTLS(tlsCfg, cfg.Logger)
		if err != nil {
			return nil, fmt.Errorf("configure internal listener TLS: %w", err)
		}
		opts = append(opts, serverOpt)
		cfg.Logger.WithFields(logging.Fields{
			"bind_addr": cfg.InternalBindAddr,
			"cert_file": certFile,
			"key_file":  keyFile,
		}).Info("Foghorn internal gRPC listener TLS: file-based internal-CA leaf")
	} else if !allowInsecureControlGRPC() {
		return nil, fmt.Errorf("internal gRPC listener requires GRPC_TLS_CERT_PATH/GRPC_TLS_KEY_PATH or GRPC_ALLOW_INSECURE=true")
	} else {
		cfg.Logger.WithField("bind_addr", cfg.InternalBindAddr).Info("Foghorn internal gRPC listener running without TLS")
	}

	opts = appendCommonInterceptors(opts, cfg)

	srv := grpcutil.NewServer(opts...)
	registerHealthAndReflection(srv)
	for _, reg := range cfg.InternalRegistrars {
		reg(srv)
	}
	return srv, nil
}

// BuildExternalGRPCServer constructs the external control gRPC server without
// binding a port. It serves cluster FQDNs via Navigator-backed ACME wildcards
// and registers only HelmsmanControl, EdgeProvisioning, health, and
// reflection. With a Navigator client it waits up to two minutes, or until ctx
// ends, for the served clusters' certificate bundles.
func BuildExternalGRPCServer(ctx context.Context, cfg GRPCServerConfig) (*grpc.Server, error) {
	rootDomain := platformRootDomain()
	tlsBundles := []*ipcpb.TLSCertBundle{}

	if navigatorClient != nil {
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		bundles, certErr := waitForServedClusterTLSBundles(waitCtx, rootDomain)
		if certErr == nil && len(bundles) > 0 {
			tlsBundles = append(tlsBundles, bundles...)
			bundleIDs := make([]string, 0, len(bundles))
			domains := make([]string, 0, len(bundles))
			for _, bundle := range bundles {
				bundleIDs = append(bundleIDs, bundle.GetBundleId())
				domains = append(domains, bundle.GetDomain())
			}
			cfg.Logger.WithFields(logging.Fields{
				"bind_addr":  cfg.ExternalBindAddr,
				"bundle_ids": bundleIDs,
				"domains":    domains,
			}).Info("Foghorn external gRPC listener TLS: Navigator ACME cluster wildcards")
		} else {
			if certErr == nil {
				certErr = fmt.Errorf("no served cluster TLS bundles found")
			}
			return nil, fmt.Errorf("navigator certificate unavailable for served Foghorn clusters: %w", certErr)
		}
	}

	var opts []grpc.ServerOption
	if len(tlsBundles) > 0 {
		if err := serverCert.StoreBundles(tlsBundles); err != nil {
			return nil, fmt.Errorf("parse external listener TLS certificates: %w", err)
		}
		creds := credentials.NewTLS(&tls.Config{
			GetCertificate: serverCert.GetCertificate,
			MinVersion:     tls.VersionTLS12,
		})
		opts = append(opts, grpc.Creds(creds))
	} else if !allowInsecureControlGRPC() {
		return nil, fmt.Errorf("external gRPC listener requires Navigator bundles or GRPC_ALLOW_INSECURE=true")
	} else {
		cfg.Logger.WithField("bind_addr", cfg.ExternalBindAddr).Info("Foghorn external gRPC listener running without TLS")
	}

	opts = appendCommonInterceptors(opts, cfg)

	srv := grpcutil.NewServer(opts...)
	ipcpb.RegisterHelmsmanControlServer(srv, &Server{})
	RegisterEdgeProvisioningService(srv)
	registerHealthAndReflection(srv, ipcpb.HelmsmanControl_ServiceDesc.ServiceName, "foghorn.EdgeProvisioningService")
	return srv, nil
}

func registerHealthAndReflection(srv *grpc.Server, serviceNames ...string) {
	hs := health.NewServer()
	hs.SetServingStatus("", grpc_health_v1.HealthCheckResponse_SERVING)
	for _, serviceName := range serviceNames {
		hs.SetServingStatus(serviceName, grpc_health_v1.HealthCheckResponse_SERVING)
	}
	fwserver.RegisterHealthServer(srv, hs)
	reflection.Register(srv)
}

func appendCommonInterceptors(opts []grpc.ServerOption, cfg GRPCServerConfig) []grpc.ServerOption {
	unaryInterceptors := []grpc.UnaryServerInterceptor{
		grpcutil.SanitizeLoggedUnaryServerInterceptor(cfg.Logger),
	}

	nodeControlMethods := jwtCapableMethods()

	if cfg.ServiceToken != "" {
		skipMethods := []string{
			"/grpc.health.v1.Health/Check",
			"/grpc.health.v1.Health/Watch",
			ipcpb.HelmsmanControl_Connect_FullMethodName,
			// The handler authenticates the capability issued on its node control session.
			ipcpb.HelmsmanControl_AdmitPublisher_FullMethodName,
			"/foghorn.EdgeProvisioningService/PreRegisterEdge",
		}
		if strings.TrimSpace(cfg.JWTSecret) != "" {
			skipMethods = append(skipMethods, nodeControlMethods...)
		}
		authInterceptor := middleware.GRPCAuthInterceptor(middleware.GRPCAuthConfig{
			ServiceToken:         cfg.ServiceToken,
			ServiceTokenAccepted: cfg.ServiceTokenAccepted,
			MetadataPolicy:       cfg.MetadataPolicy,
			Logger:               cfg.Logger,
			SkipMethods:          skipMethods,
		})
		unaryInterceptors = append([]grpc.UnaryServerInterceptor{authInterceptor}, unaryInterceptors...)
	}
	if cfg.ServiceToken != "" || strings.TrimSpace(cfg.JWTSecret) != "" {
		nodeAuth := nodeControlAuthInterceptor(cfg.ServiceToken, cfg.ServiceTokenAccepted, cfg.JWTSecret, cfg.MetadataPolicy, cfg.ValidateSession, cfg.Logger)
		unaryInterceptors = append([]grpc.UnaryServerInterceptor{nodeAuth}, unaryInterceptors...)
	}

	unaryInterceptors = append(unaryInterceptors, middleware.TenantIDFormatInterceptor())
	opts = append(opts, grpc.ChainUnaryInterceptor(unaryInterceptors...))

	if cfg.ServiceToken != "" {
		streamAuth := middleware.GRPCStreamAuthInterceptor(middleware.GRPCAuthConfig{
			ServiceToken:         cfg.ServiceToken,
			ServiceTokenAccepted: cfg.ServiceTokenAccepted,
			MetadataPolicy:       cfg.MetadataPolicy,
			Logger:               cfg.Logger,
			SkipMethods: []string{
				"/grpc.health.v1.Health/Watch",
				ipcpb.HelmsmanControl_Connect_FullMethodName,
			},
		})
		opts = append(opts, grpc.ChainStreamInterceptor(streamAuth))
	}
	return opts
}

// jwtCapableMethods are the RPCs that accept a user JWT as well as the service
// token: tenant node lifecycle, and operator diagnostics and repairs whose
// handlers require a platform-operator session. Every other method stays service-token only.
func jwtCapableMethods() []string {
	return []string{
		foghornpb.NodeControlService_SetNodeOperationalMode_FullMethodName,
		foghornpb.NodeControlService_GetNodeHealth_FullMethodName,
		foghornpb.NodeControlService_ListNodeUpdateStatus_FullMethodName,
		foghornpb.NodeControlService_DiagnoseInventory_FullMethodName,
		foghornpb.NodeControlService_DiagnoseOperations_FullMethodName,
		foghornpb.DVRControlService_DiagnoseDVR_FullMethodName,
		foghornpb.DVRControlService_InspectAsset_FullMethodName,
		foghornpb.DVRControlService_ListTenantMediaExport_FullMethodName,
		foghornpb.DVRControlService_RetainAsset_FullMethodName,
		foghornpb.DVRControlService_AuditStorageAttempts_FullMethodName,
		foghornpb.DVRControlService_ShareAsset_FullMethodName,
		foghornpb.DVRControlService_IssueOperatorViewerGrant_FullMethodName,
		foghornpb.DVRControlService_ReindexAsset_FullMethodName,
		foghornpb.DVRControlService_UndeleteAsset_FullMethodName,
		foghornpb.DVRControlService_AuditMediaRetention_FullMethodName,
		foghornpb.DVRControlService_BeginAssetRestore_FullMethodName,
		foghornpb.DVRControlService_CompleteAssetRestore_FullMethodName,
		foghornpb.DVRControlService_ResetFailedDVRChapters_FullMethodName,
		foghornpb.DVRControlService_DiagnoseMediaIndexes_FullMethodName,
		foghornpb.DVRControlService_RefinalizeDVR_FullMethodName,
		foghornpb.DVRControlService_PlanDVRSegmentRepair_FullMethodName,
		foghornpb.DVRControlService_CommitDVRSegmentRepair_FullMethodName,
		foghornpb.DVRControlService_SettleDVRSegmentRepairChapter_FullMethodName,
		foghornpb.DVRControlService_ListUnrecordedRestoreChapters_FullMethodName,
		foghornpb.MediaPlacementControlService_DiagnoseStream_FullMethodName,
		foghornpb.MediaPlacementControlService_DiagnosePlayback_FullMethodName,
		erasurepb.TenantErasureService_CountTenantData_FullMethodName,
	}
}

func nodeControlAuthInterceptor(serviceToken, serviceTokenAccepted, jwtSecret string, metadataPolicy middleware.ServiceTokenMetadataPolicy, validateSession func(context.Context, string) error, logger logging.Logger) grpc.UnaryServerInterceptor {
	protected := map[string]bool{}
	for _, method := range jwtCapableMethods() {
		protected[method] = true
	}
	serviceToken = strings.TrimSpace(serviceToken)
	jwtSecret = strings.TrimSpace(jwtSecret)
	authInterceptor := middleware.GRPCAuthInterceptor(middleware.GRPCAuthConfig{
		ServiceToken:         serviceToken,
		ServiceTokenAccepted: serviceTokenAccepted,
		JWTSecret:            []byte(jwtSecret),
		ValidateSession:      validateSession,
		MetadataPolicy:       metadataPolicy,
		Logger:               logger,
	})
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if !protected[info.FullMethod] {
			return handler(ctx, req)
		}
		if serviceToken == "" && jwtSecret == "" {
			return nil, status.Error(codes.Unauthenticated, "node lifecycle auth is not configured")
		}
		return authInterceptor(ctx, req, info, handler)
	}
}

func allowInsecureControlGRPC() bool {
	return appconfig.Current().AllowInsecure
}

// Helpers

var ErrNotConnected = status.Error(codes.Unavailable, "node not connected")

// ErrConnSuperseded is returned when a dispatch targets a control connection that a reconnect retired. It is
// distinct from ErrNotConnected and explicitly NOT relayable (shouldRelay returns false for it): the node is
// present via a NEWER session on this instance, so re-forwarding would deliver the command to the new owner
// after the caller already treated the local attempt as failed. The caller reverts/retries instead.
var ErrConnSuperseded = status.Error(codes.Unavailable, "control connection superseded by a reconnect")

// ErrFreezeProtocolUnsupported is returned by the final owning send when the target sidecar's declared
// control-protocol version is below MultipartFreezeProtocolMin. It is distinct from ErrNotConnected so the HA
// relay path does NOT re-forward it (the node IS connected here — it is simply too old): the freeze fails
// closed and the artifact stays local/retryable until the sidecar is upgraded.
var ErrFreezeProtocolUnsupported = status.Error(codes.FailedPrecondition, "sidecar control-protocol version does not support freezes uploaded in parts")

// ThumbnailStagedProtocolMin is the minimum control-protocol version a sidecar must declare to be handed a
// staged, server-minted thumbnail publication. Below it, the sidecar neither uploads to the per-attempt staging
// keys nor echoes the attempt id, so it can neither be verified nor bound to the completion CAS — the mint
// FAILS CLOSED (no legacy fixed-key overwrite path). It is above FreezeStagedProtocolMin because thumbnail staging
// is a distinct capability gated separately from freeze. Registration enforces MinControlProtocolVersion (>= this),
// so every connected sidecar satisfies the gate.
const ThumbnailStagedProtocolMin int32 = 2

// AuthoritativeInventoryProtocolMin is the minimum control-protocol version at which a sidecar emits a VERSIONED
// whole-node artifact inventory (a monotonic report_seq plus the incomplete-scan flag). A report's own report_seq is
// the per-report proof that a specific inventory is authoritative (fence-tied acceptance). Because registration
// rejects any sidecar below MinControlProtocolVersion (>= this), EVERY connected session is inventory-authoritative —
// there is no legacy inventory path.
const AuthoritativeInventoryProtocolMin int32 = ThumbnailStagedProtocolMin

// IngestGenerationFencingProtocolMin is the first control protocol that records the accepted
// PUSH_REWRITE generation and rejects stale drain/activation/deactivation commands at Helmsman.
// The durable outboxes rely on this receiver fence because a timed-out bidi Send is not transport
// cancellation and may surface later on the old connection.
const IngestGenerationFencingProtocolMin int32 = 3

// NodeIdentityProofProtocolMin is the first protocol that signs each
// registration with a persisted node identity and a one-time nonce.
const NodeIdentityProofProtocolMin int32 = 4

// RestreamRevisionFenceProtocolMin is the first protocol that echoes the
// desired target revision in restream reconciliation acknowledgements. Version
// 4 remains connectable during rolling upgrades and is mapped to the durable
// revision server-side when it returns the legacy zero value.
const RestreamRevisionFenceProtocolMin int32 = 5

// RestreamAttemptFenceProtocolMin is the first protocol that echoes a
// per-dispatch activation attempt on activation results and every restream
// status report. Foghorn does not dispatch restream work to an older session:
// silently accepting a missing echo would reopen the replay race this fence
// closes.
const RestreamAttemptFenceProtocolMin int32 = 6

// ProcessingJobInventoryProtocolMin is the first sidecar protocol that lists
// its running processing jobs in Register. Only such a registration proves
// that a job assigned to the node is no longer running there.
const ProcessingJobInventoryProtocolMin int32 = 7

// RestreamTrackPolicyProtocolMin is the first sidecar protocol that applies a
// push target's video choice instead of ignoring it.
const RestreamTrackPolicyProtocolMin int32 = 8

// IsolatedPublisherRuntimeProtocolMin preserves logical identity while using
// distinct concrete Mist names for each publisher and relay attempt.
const IsolatedPublisherRuntimeProtocolMin int32 = 11

// NodeJobInventoryHandler re-dispatches work assigned to nodeID before
// registeredAt that the node's registration did not report as running.
// current reports whether that registration's connection is still the node's
// live connection.
type NodeJobInventoryHandler func(nodeID string, reported []string, registeredAt time.Time, current func() bool)

var (
	nodeJobInventoryHandlerMu sync.Mutex
	nodeJobInventoryHandler   NodeJobInventoryHandler
)

// SetNodeJobInventoryHandler registers the handler run after a registration
// that carries a processing-job inventory.
func SetNodeJobInventoryHandler(h NodeJobInventoryHandler) {
	nodeJobInventoryHandlerMu.Lock()
	nodeJobInventoryHandler = h
	nodeJobInventoryHandlerMu.Unlock()
}

func currentNodeJobInventoryHandler() NodeJobInventoryHandler {
	nodeJobInventoryHandlerMu.Lock()
	defer nodeJobInventoryHandlerMu.Unlock()
	return nodeJobInventoryHandler
}

var (
	nodeDeletionRedriveHandlerMu sync.Mutex
	nodeDeletionRedriveHandler   func(nodeID string)
)

// SetNodeDeletionRedriveHandler registers the handler that re-sends, after a
// node registers, the artifact deletes it still owes.
func SetNodeDeletionRedriveHandler(h func(nodeID string)) {
	nodeDeletionRedriveHandlerMu.Lock()
	nodeDeletionRedriveHandler = h
	nodeDeletionRedriveHandlerMu.Unlock()
}

// RedriveNodeDeletions hands a node that has just registered to the
// registered re-drive handler.
func RedriveNodeDeletions(nodeID string) {
	nodeDeletionRedriveHandlerMu.Lock()
	h := nodeDeletionRedriveHandler
	nodeDeletionRedriveHandlerMu.Unlock()
	if h != nil {
		h(nodeID)
	}
}

// MinControlProtocolVersion is the HARD minimum a sidecar must declare in Register to connect at all. A registration
// below this is REJECTED (FailedPrecondition), not admitted under a compatibility path. This is what makes inventory
// authority session-owned rather than payload-selected: a sub-min sidecar cannot connect, so every report the
// processor sees is from an authoritative session.
const MinControlProtocolVersion int32 = NodeIdentityProofProtocolMin

// ProcessingTenantEchoProtocolMin gates jobs whose results must echo the request tenant.
const ProcessingTenantEchoProtocolMin int32 = 13

// MultipartFreezeProtocolMin is the first sidecar protocol that uploads a freeze in parts.
const MultipartFreezeProtocolMin int32 = 14

// MediaIndexProtocolMin is the first sidecar protocol that runs index jobs and reports index versions.
const MediaIndexProtocolMin int32 = 15

// NodeFetchPolicyProtocolMin is the first sidecar protocol that checks the
// addresses of clip sources and artifact peers when it connects to them.
const NodeFetchPolicyProtocolMin int32 = 16

// ControlFeatures is the SINGLE place a sidecar session's protocol-gated capabilities are decided. It is derived
// once from the negotiated control-protocol version (Register.control_protocol_version) and consumed by placement
// and handlers, so protocol behavior lives in one contract instead of scattered `if version < X` checks. Registration
// enforces MinControlProtocolVersion; newer optional capabilities remain gated during rolling upgrades.
//
// A false capability never means "drop the node": a dispatched operation the session cannot do FAILS CLOSED and the
// work stays local/retryable until the sidecar is upgraded.
type ControlFeatures struct {
	ProcessingTenantEcho     bool
	IsolatedPublisherRuntime bool
	ClaimedPublisherStop     bool
	ConfirmedSessionStop     bool // effect acknowledgement scoped to an exact node connection
	MultipartFreeze          bool // freeze uploaded in parts (>= MultipartFreezeProtocolMin)
	MediaIndexJobs           bool // index jobs and index versions (>= MediaIndexProtocolMin)
	NodeFetchPolicy          bool // addresses of other nodes checked when connecting (>= NodeFetchPolicyProtocolMin)
	StagedThumbnail          bool // server-minted staged thumbnail publication (>= ThumbnailStagedProtocolMin)
	AuthoritativeInventory   bool // versioned whole-node artifact inventory (>= AuthoritativeInventoryProtocolMin)
	RestreamRevisionFence    bool // exact desired-set revision acknowledgements (>= RestreamRevisionFenceProtocolMin)
	RestreamAttemptFence     bool // per-dispatch activation attempt echoes (>= RestreamAttemptFenceProtocolMin)
	ProcessingJobInventory   bool // running processing jobs listed in Register (>= ProcessingJobInventoryProtocolMin)
}

// ControlFeaturesForProtocol derives the capability set a declared control-protocol version supports.
func ControlFeaturesForProtocol(v int32) ControlFeatures {
	return ControlFeatures{
		ProcessingTenantEcho:     v >= ProcessingTenantEchoProtocolMin,
		IsolatedPublisherRuntime: v >= IsolatedPublisherRuntimeProtocolMin, ConfirmedSessionStop: v >= StopSessionsAckProtocolMin, ClaimedPublisherStop: v >= ClaimedPublisherStopProtocolMin,
		MultipartFreeze:        v >= MultipartFreezeProtocolMin,
		MediaIndexJobs:         v >= MediaIndexProtocolMin,
		NodeFetchPolicy:        v >= NodeFetchPolicyProtocolMin,
		StagedThumbnail:        v >= ThumbnailStagedProtocolMin,
		AuthoritativeInventory: v >= AuthoritativeInventoryProtocolMin,
		RestreamRevisionFence:  v >= RestreamRevisionFenceProtocolMin,
		RestreamAttemptFence:   v >= RestreamAttemptFenceProtocolMin,
		ProcessingJobInventory: v >= ProcessingJobInventoryProtocolMin,
	}
}

// features returns the control capabilities this connection's declared protocol version supports.
func (c *conn) features() ControlFeatures { return ControlFeaturesForProtocol(c.protocolVersion) }

// connIsCurrentOwner reports whether the node's currently-registered control connection is the SAME one that
// carried a request (matched by ownership fence). A goroutine dispatched from a since-superseded connection
// gets false, so it can decline to claim an attempt for a connection that no longer owns the node. A missing
// registry entry (never registered / cleaned up) also returns false — fail closed.
func connIsCurrentOwner(nodeID string, fence int64) bool {
	if registry == nil {
		return false
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	return c != nil && c.fence == fence
}

// NodeFreezeProtocolOK reports whether the node's LOCAL control connection declares a protocol version that
// supports staged, server-minted freeze. known=false means this instance holds no local connection for the
// node (owned by a peer, or not connected) — a caller must NOT treat that as "incapable"; the owning
// instance's session-bound interactive admission is the authority. Used as a proactive-dispatch pre-check so
// the reconciler does not repeatedly claim+revert against a known-old locally-connected sidecar.
func NodeFreezeProtocolOK(nodeID string) (ok bool, known bool) {
	if registry == nil {
		return false, false
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return false, false
	}
	return c.features().MultipartFreeze, true
}

// shouldRelay reports whether a local send error warrants a relay attempt.
// Beyond ErrNotConnected (node absent from registry), it also triggers relay
// when stream.Send failed and the node was concurrently removed — covering
// the race between a stream dying and handleHelmsmanStream cleaning up.
func shouldRelay(nodeID string, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrConnSuperseded) {
		return false // a newer LOCAL session owns the node; never re-forward to the new owner
	}
	if errors.Is(err, ErrNotConnected) {
		return true
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	return c == nil
}

// processDVRProgress handles DVR progress updates from storage Helmsman
func processDVRProgress(progress *ipcpb.DVRProgress, session NodeSession, logger logging.Logger) {
	// The DVR-owner authorization below binds the report to the dispatched recording node; that owner is
	// stored under the canonical id, so authorize/attribute against the authenticated session, never the raw key.
	storageNodeID := session.NodeID()
	dvrHash := progress.GetDvrHash()
	status := progress.GetStatus()
	segmentCount := progress.GetSegmentCount()
	sizeBytes := progress.GetSizeBytes()
	message := progress.GetMessage()

	logger.WithFields(logging.Fields{
		"dvr_hash":      dvrHash,
		"status":        status,
		"segment_count": segmentCount,
		"size_bytes":    sizeBytes,
		"message":       message,
	}).Info("DVR progress update")

	// Authorize the reporting node against the dispatched recording owner (strictly, and scoped to the
	// owning tenant) BEFORE any sink. A mismatched node — even against a terminal row — is rejected with
	// zero mutation. Fail closed when the tenant cannot be resolved or the lookup errors.
	if dvrHash != "" && storageNodeID != "" {
		tenantID, found, ownErr := dvrOwnerTenant(streamCtx(), dvrHash)
		if ownErr != nil || !found {
			logger.WithError(ownErr).WithFields(logging.Fields{
				"dvr_hash":       dvrHash,
				"reporting_node": storageNodeID,
			}).Warn("Ignoring DVR progress: no tenant-owned DVR row for hash (or lookup failed)")
			return
		}
		if authorized, chkErr := dvrReportNodeAuthorized(streamCtx(), dvrHash, tenantID, storageNodeID, dvrAuthStrict); chkErr != nil || !authorized {
			logger.WithError(chkErr).WithFields(logging.Fields{
				"dvr_hash":       dvrHash,
				"reporting_node": storageNodeID,
			}).Warn("Ignoring DVR progress: reporting node is not the dispatched recording owner (or lookup failed)")
			return
		}
	}

	// The durable progress write classifies the report: applied=true only for an accepted active
	// transition. A terminal/finalizing no-op does not mirror into stream-instance state.
	applied, perr := state.DefaultManager().ApplyDVRProgress(dvrWriterReportContext(streamCtx(), progress.GetSourceRuntimeName()), dvrHash, status, uint64(sizeBytes), uint32(segmentCount), storageNodeID)
	if perr != nil {
		logger.WithError(perr).WithField("dvr_hash", dvrHash).Debug("ApplyDVRProgress failed")
	}

	// Refresh artifact_nodes / emit node-copy GAINED ONLY for an accepted active transition. A terminal
	// no-op must not revive node presence or re-emit GAINED for a settled recording.
	if applied && db != nil && dvrHash != "" && storageNodeID != "" {
		if err := foghorndb.New(db).RefreshDVRArtifactNodeProgress(streamCtx(), foghorndb.RefreshDVRArtifactNodeProgressParams{
			ArtifactHash: dvrHash, NodeID: storageNodeID,
			SegmentCount: sql.NullInt32{Int32: int32(segmentCount), Valid: true}, SizeBytes: sql.NullInt64{Int64: int64(sizeBytes), Valid: true},
		}); err != nil {
			logger.WithError(err).WithFields(logging.Fields{
				"dvr_hash": dvrHash,
				"node_id":  storageNodeID,
			}).Warn("Failed to refresh active DVR artifact node from progress update")
		} else if rerr := RefreshNodeCopy(streamCtx(), dvrHash, storageNodeID); rerr != nil {
			logger.WithError(rerr).WithField("dvr_hash", dvrHash).Warn("Failed to emit node-copy GAINED after DVR progress refresh")
		}
	}
}

// processDVRStopped handles DVR completion from storage Helmsman. It returns once the report is
// settled; an error means a database step did not commit and the report must be delivered again.
func processDVRStopped(stopped *ipcpb.DVRStopped, session NodeSession, sentAt *timestamppb.Timestamp, logger logging.Logger) error {
	// FinalizeDVR binds the completion to the dispatched recording node (ReportingNodeID); that owner is the
	// canonical id, so authorize/attribute against the authenticated session, never the raw registry key.
	storageNodeID := session.NodeID()
	dvrHash := stopped.GetDvrHash()
	status := stopped.GetStatus()
	errorMsg := stopped.GetError()
	manifestPath := stopped.GetManifestPath()
	durationSeconds := stopped.GetDurationSeconds()
	sizeBytes := stopped.GetSizeBytes()

	logger.WithFields(logging.Fields{
		"dvr_hash":         dvrHash,
		"status":           status,
		"manifest_path":    manifestPath,
		"duration_seconds": durationSeconds,
		"size_bytes":       sizeBytes,
		"error":            errorMsg,
	}).Info("DVR recording completed")
	if dvrHash == "" {
		return nil
	}

	// Sidecar reports its local view; Foghorn drives the canonical state
	// machine through FinalizeDVR(). The "stopped" alias maps to "completed"
	// for the new state machine; "deleted" passes through unchanged so the
	// retention cleanup path still works.
	if status == "deleted" {
		// Helmsman sends this only after removing the recording's local files, so it retires the
		// reporting node's placement exactly as ArtifactDeleted does. The placement is the authenticated
		// session's own, so retiring it does not depend on the recording-owner check below: orphan
		// cleanup re-drives the delete to every node still holding a copy, owner or not.
		deletion := &ipcpb.ArtifactDeleted{
			ArtifactHash: dvrHash,
			ArtifactType: "dvr",
			Reason:       "manual",
			NodeId:       storageNodeID,
		}
		if sentAt != nil {
			deletion.DeletedAtMs = sentAt.AsTime().UnixMilli()
		}
		if err := artifactDeletedHandler(streamCtx(), deletion); err != nil {
			return err
		}

		// Bind the deleted report to the dispatched recording node (the finalize branch below is bound
		// inside FinalizeDVR via ReportingNodeID). A report from any other node for an existing recording
		// is rejected without mutating; a duplicate delete against a genuinely absent row is a safe no-op
		// (idempotent-stop mode). The owner check is scoped to the tenant that owns the hash. Fail closed
		// on a tenant-lookup query error: abort with no state mutation.
		tenantID, found, ownErr := dvrOwnerTenant(streamCtx(), dvrHash)
		if ownErr != nil {
			logger.WithError(ownErr).WithFields(logging.Fields{"dvr_hash": dvrHash, "reporting_node": storageNodeID}).
				Warn("Ignoring DVRStopped(deleted): owner-tenant lookup failed; failing closed")
			return fmt.Errorf("resolve dvr owner tenant: %w", ownErr)
		}
		if found {
			ok, chkErr := dvrReportNodeAuthorized(streamCtx(), dvrHash, tenantID, storageNodeID, dvrAuthIdempotentStop)
			if chkErr != nil || !ok {
				logger.WithError(chkErr).WithFields(logging.Fields{"dvr_hash": dvrHash, "reporting_node": storageNodeID}).
					Warn("Ignoring DVRStopped(deleted): reporting node is not the dispatched recording owner (or lookup failed)")
				if chkErr != nil {
					return fmt.Errorf("verify dvr delete reporting node: %w", chkErr)
				}
				return nil
			}
		}
		if applyErr := state.DefaultManager().ApplyDVRStopped(streamCtx(), dvrHash, "deleted", int64(durationSeconds), uint64(sizeBytes), manifestPath, errorMsg, storageNodeID); applyErr != nil {
			logger.WithError(applyErr).WithField("dvr_hash", dvrHash).Warn("ApplyDVRStopped(deleted) failed")
		}
		// The authoritative DELETED lifecycle event is emitted in-transaction by SoftDeleteDVRAndChapters
		// (the deletion path), so a sidecar 'deleted' report does NOT emit a second, duplicate event.
		return nil
	}

	// Drive the idempotent finalize transition. FinalizeDVR retries bounded
	// pending uploads, classifies any remaining gaps, closes the current
	// chapter as VOD, and transitions the artifact to a terminal state. The
	// sidecar's status field here is advisory; Foghorn's classification is
	// authoritative.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// A stop report that names no writer is the owner node stating it holds no writer for the
	// recording (Helmsman sends it when it has no job for the recording and Mist runs no push
	// for it), so the writer fence has nothing to compare and the report settles the recording
	// from the ledger. A named writer is fenced by dvrStopReportMatches.
	if runtime := stopped.GetSourceRuntimeName(); runtime != "" {
		ctx = dvrWriterReportContext(ctx, runtime)
	}
	var unrecordedSession string
	final, err := FinalizeDVR(ctx, dvrHash, FinalizeOptions{
		ReportedStatus:         status,
		StartedAtUnix:          stopped.GetStartedAt(),
		ReportedEndedAtUnix:    stopped.GetEndedAt(),
		ReportedError:          errorMsg,
		DurationSeconds:        int64(durationSeconds),
		SizeBytes:              uint64(sizeBytes),
		StorageNodeID:          storageNodeID,
		ReportingNodeID:        storageNodeID,
		WriterEndedSourceState: stopped.GetSourceState(),
		DetachedSession:        &unrecordedSession,
		WriterOutcomeUnknown:   stopped.GetWriterOutcomeUnknown(),
		RetainStopObligation:   stopped.GetWriterOutcomeUnknown(),
	})
	if err != nil {
		if final.ArtifactStatus == "" {
			logger.WithError(err).WithField("dvr_hash", dvrHash).Error("FinalizeDVR failed")
			// A rejected report (NoOp) is final; anything else did not commit.
			if final.NoOp {
				return nil
			}
			return fmt.Errorf("finalize dvr: %w", err)
		}
		logger.WithError(err).WithFields(logging.Fields{
			"dvr_hash":     dvrHash,
			"final_status": final.ArtifactStatus,
		}).Warn("FinalizeDVR completed with follow-up error")
	}
	if applyErr := state.DefaultManager().ApplyDVRStopped(streamCtx(), dvrHash, final.ArtifactStatus, int64(durationSeconds), uint64(sizeBytes), final.ManifestPath, errorMsg, storageNodeID); applyErr != nil {
		logger.WithError(applyErr).WithField("dvr_hash", dvrHash).Warn("ApplyDVRStopped after FinalizeDVR failed")
	}
	// The terminal DVR STOPPED lifecycle event is enqueued INSIDE FinalizeDVR's transaction (durable,
	// atomic with the terminal state) — no separate crash-lossy callback here.
	// The fresh recording starts once the ended one is settled, so the two never overlap.
	if stopped.GetWriterOutcomeUnknown() && final.ArtifactStatus != "" {
		DispatchDVRStops([]DVRStopClaim{{DVRHash: dvrHash, StorageNodeID: storageNodeID}}, logger)
	}
	if unrecordedSession != "" && unrecordedSessionHandler != nil {
		unrecordedSessionHandler(unrecordedSession)
	}
	return nil
}

// unrecordedSessionHandler starts a fresh recording for a live session whose recording
// ended; DVR intent recovery is the backstop when it is unset or fails.
var unrecordedSessionHandler func(sessionID string)

// SetUnrecordedSessionHandler registers the handler that records a live session afresh
// once its ended recording is settled. Set once at startup.
func SetUnrecordedSessionHandler(fn func(sessionID string)) { unrecordedSessionHandler = fn }

// ResolveClipHash implements the ResolveClipHash RPC method
func (s *Server) ResolveClipHash(ctx context.Context, req *ipcpb.ClipHashRequest) (*ipcpb.ClipHashResponse, error) {
	if clipHashResolver == nil {
		return nil, status.Error(codes.Unimplemented, "clip hash resolution not configured")
	}

	tenantID, streamName, err := clipHashResolver(req.GetClipHash())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	if tenantID == "" {
		return nil, status.Error(codes.NotFound, "clip not found")
	}

	return &ipcpb.ClipHashResponse{
		ClipHash:   req.GetClipHash(),
		TenantId:   tenantID,
		StreamName: streamName,
	}, nil
}

// Global references to handlers' load balancer (set by handlers.Init)
var loadBalancerInstance LoadBalancerInterface

// LoadBalancerInterface defines methods needed from the load balancer
type LoadBalancerInterface interface {
	GetNodes() map[string]state.NodeState
	GetNodeByID(nodeID string) (string, error)
	GetNodeIDByHost(host string) string
}

// SetLoadBalancer allows handlers package to inject the load balancer instance
func SetLoadBalancer(lb LoadBalancerInterface) {
	loadBalancerInstance = lb
}

// getDTSCOutputURI constructs the DTSC output URI for a given node using MistServer outputs configuration
func getDTSCOutputURI(nodeID string, logger logging.Logger) string {
	// Get node state from unified state manager
	nodeState := state.DefaultManager().GetNodeState(nodeID)
	if nodeState == nil {
		logger.WithField("node_id", nodeID).Info("Node state not found")
		return ""
	}

	if nodeState.Outputs == nil {
		logger.WithField("node_id", nodeID).Info("No outputs found in node state")
		return ""
	}

	// Look for DTSC output in the outputs map
	dtscOutput, exists := nodeState.Outputs["DTSC"]
	if !exists {
		logger.WithField("node_id", nodeID).Info("No DTSC output found in node outputs")
		return ""
	}

	// DTSC output format is typically "dtsc://HOST/$"
	dtscTemplate, ok := dtscOutput.(string)
	if !ok {
		logger.WithFields(logging.Fields{
			"node_id":     nodeID,
			"dtsc_output": dtscOutput,
		}).Info("DTSC output is not a string")
		return ""
	}

	hostname := ExtractPublicHostFromOutputs(nodeState.Outputs)
	if hostname == "" {
		hostname = hostOnlyForMistTemplate(nodeState.BaseURL)
	} else {
		hostname = hostOnlyForMistTemplate(hostname)
	}
	if hostname == "" {
		logger.WithField("node_id", nodeID).Info("Unable to determine DTSC host")
		return ""
	}

	// Replace HOST placeholder with actual hostname
	dtscURI := strings.ReplaceAll(dtscTemplate, "HOST", hostname)

	// Use the template's static prefix when checking DVR readiness.
	baseDTSCURI := strings.ReplaceAll(dtscURI, "$", "")

	// Remove trailing slash if present
	baseDTSCURI = strings.TrimSuffix(baseDTSCURI, "/")
	baseDTSCURI = normalizeDTSCBaseURI(baseDTSCURI)

	logger.WithFields(logging.Fields{
		"node_id":       nodeID,
		"hostname":      hostname,
		"dtsc_template": dtscTemplate,
		"dtsc_uri":      baseDTSCURI,
	}).Info("Constructed DTSC base URI")

	return baseDTSCURI
}

func normalizeDTSCBaseURI(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "dtsc" || u.Host == "" {
		return raw
	}
	if u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), "4200")
	}
	return strings.TrimSuffix(u.String(), "/")
}

// GetDTSCBase returns the DTSC base URI (e.g., dtsc://HOST:PORT) for a node.
func GetDTSCBase(nodeID string, logger logging.Logger) string {
	return getDTSCOutputURI(nodeID, logger)
}

// BuildDTSCURI returns a full DTSC URI for a Mist stream on a node.
// streamName must include the Mist prefix (e.g. "live+<internal_name>",
// "dvr+<dvr_internal_name>") — the prefix is meaningful to Mist's input
// routing on the pulling node and this function is prefix-agnostic.
func BuildDTSCURI(nodeID, streamName string, logger logging.Logger) string {
	base := GetDTSCBase(nodeID, logger)
	if base == "" || streamName == "" {
		return ""
	}
	base = strings.TrimSuffix(base, "/")
	return base + "/" + streamName
}

// GetNodeOutputs returns the outputs for a given node ID (for viewer endpoint resolution)
func GetNodeOutputs(nodeID string) (*NodeOutputs, bool) {
	ns := state.DefaultManager().GetNodeState(nodeID)
	if ns != nil && (ns.Outputs != nil || ns.OutputsRaw != "") {
		return &NodeOutputs{
			NodeID:          nodeID,
			BaseURL:         ns.BaseURL,
			OutputsJSON:     ns.OutputsRaw,
			Outputs:         ns.Outputs,
			PlaybackFormats: ns.NodePlaybackFormats(),
			LastUpdate:      ns.LastUpdate,
		}, true
	}
	if db != nil && nodeID != "" {
		row, err := foghorndb.New(db).GetPersistedNodeOutputs(context.Background(), nodeID)
		if err == nil {
			baseURL, outputsRaw := row.BaseUrl, row.OutputsJson
			var outputs map[string]any
			if outputsRaw != "" {
				if err := json.Unmarshal([]byte(outputsRaw), &outputs); err != nil {
					return nil, false
				}
			}
			if len(outputs) > 0 {
				formats, _ := state.PersistedPlaybackFormats(row.PlaybackFormatsJson, outputs)
				return &NodeOutputs{
					NodeID:          nodeID,
					BaseURL:         baseURL,
					OutputsJSON:     outputsRaw,
					Outputs:         outputs,
					PlaybackFormats: formats,
				}, true
			}
		}
	}
	return nil, false
}

// Global handlers set by handlers package for trigger processing
var mistTriggerProcessor MistTriggerProcessor

// MistTriggerProcessor interface for handling MistServer triggers
type MistTriggerProcessor interface {
	ProcessTrigger(triggerType string, rawPayload []byte, nodeID string) (string, bool, error)
	ProcessTypedTrigger(trigger *ipcpb.MistTrigger) (string, bool, error)
}

// ErrTriggerPublish marks a trigger whose event could not be published to Decklog.
var ErrTriggerPublish = errors.New("publish trigger event")

// classifyTriggerError maps a processor error to the ack error_code and
// retryable flag Helmsman uses to decide between backoff-and-resend vs
// dead-letter.
func classifyTriggerError(err error) (ipcpb.TriggerAckErrorCode, bool) {
	if err == nil {
		return ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_NONE, false
	}
	// A request Foghorn could not decide is never a final outcome, whatever
	// caused it, so a redelivery runs the handler again.
	if playbackUndecided(err) {
		return ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_DOWNSTREAM_UNAVAILABLE, true
	}
	if ingestErr, ok := errors.AsType[*ingesterrors.IngestError](err); ok {
		if retryable, explicit := ingestErr.RetryableOverride(); explicit {
			// Disposition and diagnostic class are independent. A deterministic
			// internal lifecycle outcome is terminal without pretending it was a
			// schema violation.
			return ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_INTERNAL, retryable
		}
		switch ingestErr.Code {
		case ipcpb.IngestErrorCode_INGEST_ERROR_INVALID_STREAM_KEY,
			ipcpb.IngestErrorCode_INGEST_ERROR_ACCOUNT_SUSPENDED,
			ipcpb.IngestErrorCode_INGEST_ERROR_PAYMENT_REQUIRED,
			ipcpb.IngestErrorCode_INGEST_ERROR_DUPLICATE_INGEST,
			ipcpb.IngestErrorCode_INGEST_ERROR_FREE_TIER_EXHAUSTED,
			ipcpb.IngestErrorCode_INGEST_ERROR_TENANT_STREAM_CAP,
			ipcpb.IngestErrorCode_INGEST_ERROR_PLACEMENT_DENIED,
			ipcpb.IngestErrorCode_INGEST_ERROR_BLOCKED:
			return ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_SCHEMA, false
		case ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT:
			return ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_DOWNSTREAM_UNAVAILABLE, true
		default:
			return ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_INTERNAL, true
		}
	}
	// Everything else is retried. Helmsman resends with the same
	// source_event_id; downstream dedupe (raw_mist_triggers + canonical ledger
	// argMax) collapses duplicates. The code names what failed.
	if errors.Is(err, ErrTriggerPublish) {
		return ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_KAFKA_PUBLISH, true
	}
	if state := database.SQLState(err); databaseRefusedValue(state) {
		return ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_DATABASE_REJECTED, true
	} else if state != "" {
		return ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_DOWNSTREAM_UNAVAILABLE, true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_DOWNSTREAM_UNAVAILABLE, true
	}
	if code := status.Code(err); code == codes.Unavailable || code == codes.DeadlineExceeded {
		return ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_DOWNSTREAM_UNAVAILABLE, true
	}
	return ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_INTERNAL, true
}

// databaseRefusedValue reports whether a SQLSTATE means the database refuses
// the value itself, so the same write fails until its schema changes: data
// exceptions, and not-null and check violations. Unique and foreign key
// violations depend on other rows, and a retry can find them changed.
func databaseRefusedValue(state string) bool {
	return strings.HasPrefix(state, "22") || state == "23502" || state == "23514"
}

// sendMistTriggerAck delivers the durable ack back to Helmsman on the
// same control stream. Caller invokes for any mist.IsDurableTriggerType
// trigger regardless of blocking flag.
// mistTriggerRefusal reports whether a trigger error is a decision about the
// request (an offline or starting stream, a publisher Commodore or placement
// refused) rather than a fault in processing it.
func mistTriggerRefusal(err error) bool {
	if errors.Is(err, ErrLiveSourceOffline) || errors.Is(err, ErrLiveSourceStarting) {
		return true
	}
	var refusal *PlaybackRefusal
	if errors.As(err, &refusal) {
		return true
	}
	ingestErr, ok := errors.AsType[*ingesterrors.IngestError](err)
	if !ok {
		return false
	}
	switch ingestErr.Code {
	case ipcpb.IngestErrorCode_INGEST_ERROR_NONE, ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT:
		return false
	default:
		return true
	}
}

// blockingTriggerErrorResponse is the answer to a blocking trigger whose
// processing returned an error. Helmsman tells MistServer that the handler is
// unavailable for the internal and timeout codes, and that the request is
// denied for every other one.
//
// A viewer of a stream that is offline is denied with that reason: nothing is
// unavailable, and a player retries an unavailable handler every second. A
// stream that is still starting stays retryable.
//
// A viewer request Foghorn cannot decide keeps the internal code and adds the
// use-grant action: Helmsman may admit on its saved grant, and a Helmsman
// that does not know the action answers the internal code as unavailable. Its
// reason says whether the control plane failed or timed out, for the edge's log.
func blockingTriggerErrorResponse(requestID, triggerType string, err error) *ipcpb.MistTriggerResponse {
	response := &ipcpb.MistTriggerResponse{RequestId: requestID, Abort: true, ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL}
	if playbackUndecided(err) &&
		(triggerType == string(mist.TriggerPlayRewrite) || triggerType == string(mist.TriggerUserNew)) {
		response.Action = ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_GRANT
		response.Reason = "control_plane_unavailable"
		if errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded {
			response.Reason = "control_plane_timeout"
		}
		return response
	}
	if ingestErr, ok := errors.AsType[*ingesterrors.IngestError](err); ok {
		response.ErrorCode = ingestErr.Code
		return response
	}
	if triggerType != string(mist.TriggerPlayRewrite) {
		return response
	}
	reason := ""
	if refusal, refused := errors.AsType[*PlaybackRefusal](err); refused {
		reason = refusal.Reason
	} else if errors.Is(err, ErrLiveSourceOffline) {
		reason = "offline"
	}
	if reason != "" {
		response.ErrorCode = ipcpb.IngestErrorCode_INGEST_ERROR_NONE
		response.Action = ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY
		response.Reason = reason
	}
	return response
}

// blockingTriggerResponse is the answer to a blocking trigger that was
// processed without an error.
func blockingTriggerResponse(requestID, triggerType, responseText string, shouldAbort bool) *ipcpb.MistTriggerResponse {
	response := &ipcpb.MistTriggerResponse{RequestId: requestID, Response: responseText, Abort: shouldAbort}
	offlineReason, offline := strings.CutPrefix(responseText, "offline:")
	switch {
	case shouldAbort:
		response.Action = ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY
	case offline && triggerType == string(mist.TriggerStreamSource):
		// MistServer opens the value of a response that has an action as a
		// source, so an offline answer is the action with its reason.
		response.Action = ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_OFFLINE
		response.Response, response.Reason = "", offlineReason
	case responseText != "":
		response.Action = ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_VALUE
	default:
		switch triggerType {
		case string(mist.TriggerStreamSource), string(mist.TriggerStreamProcess):
			response.Action = ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_CONFIGURED
		case string(mist.TriggerPushOutStart):
			response.Action = ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_KEEP
		case string(mist.TriggerPlayRewrite), string(mist.TriggerPushRewrite), string(mist.TriggerUserNew):
			response.Action = ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY
		}
	}
	return response
}

func sendMistTriggerAck(stream ipcpb.HelmsmanControl_ConnectServer, requestID string, err error, logger logging.Logger) {
	if stream == nil {
		return
	}
	code, retryable := classifyTriggerError(err)
	ack := &ipcpb.MistTriggerAck{
		RequestId: requestID,
		Success:   err == nil,
		Retryable: retryable,
		ErrorCode: code,
	}
	if err != nil {
		ack.ErrorMessage = err.Error()
	}
	msg := &ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_MistTriggerAck{MistTriggerAck: ack},
	}
	if sendErr := stream.Send(msg); sendErr != nil {
		logger.WithFields(logging.Fields{
			"request_id": requestID,
			"error":      sendErr,
		}).Warn("Failed to send MistTriggerAck; Helmsman will retry from WAL")
	}
}

const (
	blockingTriggerReplayTTL = 10 * time.Minute
	// maxReplayEntriesPerNode bounds the answers held for one node, which
	// chooses the trigger ids they are held under.
	maxReplayEntriesPerNode = 4096
)

type blockingTriggerReplayEntry struct {
	key       string
	nodeID    string
	ready     chan struct{}
	response  *ipcpb.MistTriggerResponse
	expiresAt time.Time
}

var blockingTriggerReplay = struct {
	sync.Mutex
	entries   map[string]*blockingTriggerReplayEntry
	perNode   map[string]int
	lastSweep time.Time
}{entries: map[string]*blockingTriggerReplayEntry{}, perNode: map[string]int{}}

func acquireBlockingTriggerReplay(nodeID, triggerKey string) (*blockingTriggerReplayEntry, bool) {
	digest := sha256.Sum256([]byte(nodeID + "\x1f" + triggerKey))
	key := string(digest[:])
	now := time.Now()
	blockingTriggerReplay.Lock()
	defer blockingTriggerReplay.Unlock()
	if now.Sub(blockingTriggerReplay.lastSweep) >= time.Minute {
		for replayKey, entry := range blockingTriggerReplay.entries {
			if !now.Before(entry.expiresAt) {
				dropBlockingTriggerReplayLocked(replayKey, entry)
			}
		}
		blockingTriggerReplay.lastSweep = now
	}
	if entry := blockingTriggerReplay.entries[key]; entry != nil && now.Before(entry.expiresAt) {
		return entry, false
	}
	entry := &blockingTriggerReplayEntry{key: key, nodeID: nodeID, ready: make(chan struct{}), expiresAt: now.Add(blockingTriggerReplayTTL)}
	if stale := blockingTriggerReplay.entries[key]; stale != nil {
		dropBlockingTriggerReplayLocked(key, stale)
	}
	// Past the bound the trigger is still handled; its answer is not kept.
	if blockingTriggerReplay.perNode[nodeID] >= maxReplayEntriesPerNode {
		return entry, true
	}
	blockingTriggerReplay.entries[key] = entry
	blockingTriggerReplay.perNode[nodeID]++
	return entry, true
}

func dropBlockingTriggerReplayLocked(key string, entry *blockingTriggerReplayEntry) {
	delete(blockingTriggerReplay.entries, key)
	if blockingTriggerReplay.perNode[entry.nodeID] <= 1 {
		delete(blockingTriggerReplay.perNode, entry.nodeID)
		return
	}
	blockingTriggerReplay.perNode[entry.nodeID]--
}

func completeBlockingTriggerReplay(entry *blockingTriggerReplayEntry, response *ipcpb.MistTriggerResponse, retain bool) {
	blockingTriggerReplay.Lock()
	entry.response = cloneMistTriggerResponse(response)
	if !retain && blockingTriggerReplay.entries[entry.key] == entry {
		dropBlockingTriggerReplayLocked(entry.key, entry)
	}
	close(entry.ready)
	blockingTriggerReplay.Unlock()
}

func cloneMistTriggerResponse(response *ipcpb.MistTriggerResponse) *ipcpb.MistTriggerResponse {
	if response == nil {
		return nil
	}
	return &ipcpb.MistTriggerResponse{
		RequestId:          response.RequestId,
		Response:           response.Response,
		Abort:              response.Abort,
		ErrorCode:          response.ErrorCode,
		IngestGeneration:   response.IngestGeneration,
		IngestConnectorPid: response.IngestConnectorPid,
		Action:             response.Action,
		Reason:             response.Reason,
	}
}

// processMistTrigger processes typed MistServer triggers forwarded from Helmsman
func processMistTrigger(trigger *ipcpb.MistTrigger, session NodeSession, stream ipcpb.HelmsmanControl_ConnectServer, logger logging.Logger) {
	nodeID := session.NodeID()
	if trigger != nil {
		// Bind the trigger to THIS connection's IMMUTABLE authenticated session (captured at Register and passed
		// by value), never the payload and never a registry re-fetch: overwrite the self-asserted node_id with
		// the canonical authenticated id, and the cluster_id with the session's server-resolved cluster. A node
		// therefore cannot attribute routing/storage/lifecycle/accounting effects to another node/cluster by
		// naming them in the payload, and a reconnect can't substitute a newer session for this connection's
		// work. There is NO local-cluster fallback: an authenticated connection carries its resolved cluster.
		trigger.NodeId = nodeID
		cid := strings.TrimSpace(session.ClusterID)
		trigger.ClusterId = stringPtrIfNotEmpty(cid)
		controlCellID := strings.TrimSpace(localControlCellID)
		trigger.ControlCellId = stringPtrIfNotEmpty(controlCellID)
		// Origin is resource identity, not connection identity. Nodes cannot assert it;
		// the trigger processor restores it only from server-owned stream/artifact state.
		trigger.OriginClusterId = nil
		// Only node-scoped events and opaque parse fallbacks use node ownership.
		// Dispatch by payload, so a media event cannot claim node attribution by
		// changing its trigger label. Resource handlers resolve their own tenant.
		trigger.TenantId = nil
		switch trigger.GetTriggerPayload().(type) {
		case *ipcpb.MistTrigger_NodeLifecycleUpdate, *ipcpb.MistTrigger_RawMistWebhook:
			trigger.TenantId = stringPtrIfNotEmpty(strings.TrimSpace(session.OwnerTenantID))
		}
		syncMistTriggerPlacement(trigger, cid, controlCellID)
	}

	triggerType := trigger.GetTriggerType()
	requestID := trigger.GetRequestId()
	blocking := trigger.GetBlocking()
	needsDurableAck := mist.IsDurableTriggerType(triggerType)
	currentAdmissionRead := triggerType == string(mist.TriggerStreamSource) ||
		triggerType == string(mist.TriggerPlayRewrite) || triggerType == string(mist.TriggerUserNew)

	if !controlStreamIsCurrentOrUntracked(nodeID, stream) ||
		(currentAdmissionRead && !sourceConnectionSessionCurrent(session, stream)) {
		incMistTrigger(triggerType, blocking, "stale_connection")
		logger.WithFields(logging.Fields{
			"trigger_type": triggerType,
			"request_id":   requestID,
			"node_id":      nodeID,
		}).Warn("Dropping MistServer trigger from stale Helmsman control stream")
		if blocking {
			response := &ipcpb.MistTriggerResponse{
				RequestId: requestID,
				Response:  "",
				Abort:     true,
				ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL,
			}
			recordPlaybackAnswer(trigger, response, errStreamNotCurrent)
			sendMistTriggerResponse(stream, response, logger)
		}
		if needsDurableAck {
			sendMistTriggerAck(stream, requestID, errStreamNotCurrent, logger)
		}
		return
	}

	var replayEntry *blockingTriggerReplayEntry
	// Admission and source resolution are current reads. Transport retries must
	// recheck revocation and pull state rather than replay an old allow or URL.
	if blocking && trigger.GetTriggerUuid() != "" && !currentAdmissionRead {
		entry, owner := acquireBlockingTriggerReplay(nodeID, triggerType+"\x1f"+trigger.GetTriggerUuid())
		if !owner {
			select {
			case <-entry.ready:
			case <-stream.Context().Done():
				return
			}
			response := cloneMistTriggerResponse(entry.response)
			if response != nil {
				response.RequestId = requestID
				sendMistTriggerResponse(stream, response, logger)
			}
			return
		}
		replayEntry = entry
	}

	logger.WithFields(logging.Fields{
		"trigger_type":   triggerType,
		"request_id":     requestID,
		"node_id":        nodeID,
		"blocking":       blocking,
		"payload_type":   fmt.Sprintf("%T", trigger.GetTriggerPayload()),
		"payload_is_nil": trigger.GetTriggerPayload() == nil,
	}).Debug("Processing typed MistServer trigger")

	if mistTriggerProcessor == nil {
		incMistTrigger(triggerType, blocking, "processor_missing")
		logger.Error("MistTriggerProcessor not set, cannot process triggers")
		if blocking {
			// Send error response for blocking triggers
			response := &ipcpb.MistTriggerResponse{
				RequestId: requestID,
				Response:  "",
				Abort:     true,
			}
			if replayEntry != nil {
				completeBlockingTriggerReplay(replayEntry, response, false)
			}
			sendMistTriggerResponse(stream, response, logger)
		}
		if needsDurableAck {
			sendMistTriggerAck(stream, requestID, fmt.Errorf("processor not configured"), logger)
		}
		return
	}

	// Process the typed trigger directly through the handlers package
	var responseText string
	var shouldAbort bool
	var err error
	if processor, ok := mistTriggerProcessor.(publisherAdmissionProcessor); ok && trigger.GetPushRewrite() != nil {
		requestCtx, cancel := LegacyPublisherContext(stream.Context(), trigger)
		release, queueErr := acquirePublisherAdmission(requestCtx)
		if queueErr != nil {
			shouldAbort, err = true, queueErr
		} else {
			responseText, shouldAbort, err = processor.ProcessPublisher(publisherRuntimeContext(requestCtx, session.ProtocolVersion), trigger)
			release()
		}
		cancel()
	} else {
		responseText, shouldAbort, err = mistTriggerProcessor.ProcessTypedTrigger(trigger)
	}
	if currentAdmissionRead && !sourceConnectionSessionCurrent(session, stream) {
		responseText, shouldAbort, err = "", true, errStreamNotCurrent
	}
	if err != nil {
		incMistTrigger(triggerType, blocking, "processed_error")
		fields := logging.Fields{
			"trigger_type": triggerType,
			"request_id":   requestID,
			"error":        err,
		}
		if mistTriggerRefusal(err) {
			logger.WithFields(fields).Info("MistServer trigger refused")
		} else {
			logger.WithFields(fields).Error("Failed to process MistServer trigger")
		}

		if blocking {
			response := blockingTriggerErrorResponse(requestID, triggerType, err)
			recordPlaybackAnswer(trigger, response, err)
			if replayEntry != nil {
				// A terminal business rejection is a completed trigger outcome and
				// must replay exactly like an approval. Retryable infrastructure
				// failures wake current waiters but leave a later delivery free to
				// execute the handler again.
				// So does a duplicate refusal: it holds only while the other publisher
				// does, and Helmsman asks again under the same trigger once it has
				// ended a publisher that delivered nothing.
				_, retryable := classifyTriggerError(err)
				retain := !retryable && response.GetErrorCode() != ipcpb.IngestErrorCode_INGEST_ERROR_DUPLICATE_INGEST
				completeBlockingTriggerReplay(replayEntry, response, retain)
			}
			sendMistTriggerResponse(stream, response, logger)
		}
		if needsDurableAck {
			sendMistTriggerAck(stream, requestID, err, logger)
		}
		return
	}

	if shouldAbort {
		incMistTrigger(triggerType, blocking, "processed_abort")
	} else {
		incMistTrigger(triggerType, blocking, "processed_ok")
	}

	// For non-blocking triggers, we're done — unless the trigger type
	// requires a durable ack (Helmsman has a WAL row waiting).
	if !blocking {
		if needsDurableAck {
			sendMistTriggerAck(stream, requestID, nil, logger)
		}
		logger.WithFields(logging.Fields{
			"trigger_type": triggerType,
			"request_id":   requestID,
		}).Debug("Successfully processed non-blocking trigger")
		return
	}

	// For blocking triggers, send the response back to Helmsman
	response := blockingTriggerResponse(requestID, triggerType, responseText, shouldAbort)
	if !shouldAbort && trigger.GetPushRewrite() != nil {
		response.IngestGeneration = trigger.GetEventId()
		response.IngestConnectorPid = trigger.GetPushRewrite().GetPid()
	}
	if replayEntry != nil {
		completeBlockingTriggerReplay(replayEntry, response, true)
	}

	sendMistTriggerResponse(stream, response, logger)
	if needsDurableAck {
		// A blocking trigger that also needs durable ack: send both. The
		// blocking response is what Mist waits on; the ack is what
		// Helmsman uses to truncate its WAL row.
		sendMistTriggerAck(stream, requestID, nil, logger)
	}

	// Trigger responses can contain source credentials or process capabilities.
	logger.WithFields(logging.Fields{
		"trigger_type":   triggerType,
		"request_id":     requestID,
		"response_bytes": len(responseText),
		"abort":          shouldAbort,
	}).Info("Sent MistTrigger response")
}

func syncMistTriggerPlacement(trigger *ipcpb.MistTrigger, clusterID, controlCellID string) {
	originClusterID := trigger.GetOriginClusterId()
	clusterIDPtr := stringPtrIfNotEmpty(clusterID)
	originClusterIDPtr := stringPtrIfNotEmpty(originClusterID)
	controlCellIDPtr := stringPtrIfNotEmpty(controlCellID)
	switch payload := trigger.GetTriggerPayload().(type) {
	case *ipcpb.MistTrigger_ViewerConnect:
		if payload.ViewerConnect == nil {
			return
		}
		payload.ViewerConnect.ClusterId = clusterIDPtr
		payload.ViewerConnect.OriginClusterId = originClusterIDPtr
		payload.ViewerConnect.ControlCellId = controlCellIDPtr
	case *ipcpb.MistTrigger_ViewerDisconnect:
		if payload.ViewerDisconnect == nil {
			return
		}
		payload.ViewerDisconnect.ClusterId = clusterIDPtr
		payload.ViewerDisconnect.OriginClusterId = originClusterIDPtr
		payload.ViewerDisconnect.ControlCellId = controlCellIDPtr
	case *ipcpb.MistTrigger_StorageLifecycleData:
		if payload.StorageLifecycleData == nil {
			return
		}
		payload.StorageLifecycleData.ClusterId = clusterIDPtr
		payload.StorageLifecycleData.OriginClusterId = originClusterIDPtr
		payload.StorageLifecycleData.ControlCellId = controlCellIDPtr
	case *ipcpb.MistTrigger_ProcessBilling:
		if payload.ProcessBilling == nil {
			return
		}
		payload.ProcessBilling.ClusterId = clusterIDPtr
		payload.ProcessBilling.OriginClusterId = originClusterIDPtr
		payload.ProcessBilling.ControlCellId = controlCellIDPtr
	}
}

// sendMistTriggerResponse sends a MistTriggerResponse back to Helmsman
func sendMistTriggerResponse(stream ipcpb.HelmsmanControl_ConnectServer, response *ipcpb.MistTriggerResponse, logger logging.Logger) {
	msg := &ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_MistTriggerResponse{MistTriggerResponse: response},
	}

	if err := stream.Send(msg); err != nil {
		logger.WithFields(logging.Fields{
			"request_id": response.RequestId,
			"error":      err,
		}).Error("Failed to send MistTrigger response")
	}
}

// resolveOperationalMode determines the authoritative mode for a node.
// Priority: DB-persisted mode > Helmsman's requested mode > default (NORMAL).
func resolveOperationalMode(nodeID string, requestedMode ipcpb.NodeOperationalMode) ipcpb.NodeOperationalMode {
	// Check if we have a persisted mode in state (loaded from DB on startup or set by admin)
	persistedMode := state.DefaultManager().GetNodeOperationalMode(nodeID)
	if persistedMode != "" && persistedMode != state.NodeModeNormal {
		// Non-normal mode is persisted (admin set it), use that
		switch persistedMode {
		case state.NodeModeDraining:
			return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_DRAINING
		case state.NodeModeMaintenance:
			return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_MAINTENANCE
		}
	}

	// No persisted override, honor Helmsman's request if valid
	if requestedMode != ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_UNSPECIFIED {
		return requestedMode
	}

	return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL
}

// Config seed composition and sending
var geoipReader *geoip.Reader

// edgeTelemetryTokenTTL bounds how long a node without a control connection can
// write metrics: one that lost it, or one still being installed, whose first
// registration replaces the token. RefreshLocalEdgeTelemetryTokens renews the
// token of a connected node at half this age.
const edgeTelemetryTokenTTL = 12 * time.Hour

func composeConfigSeedCandidate(nodeID string, _ []string, peerAddr string, operationalMode ipcpb.NodeOperationalMode, clusterID string) (*ipcpb.ConfigSeed, configSeedFallback) {
	var lat, lon float64
	var loc string
	var ownerTenantID string
	ownerResolved := false
	clusterResolved := strings.TrimSpace(clusterID) != ""
	budget := state.DefaultNodeCapacity()
	capacityResolved := false

	if geoipReader != nil {
		if gd := geoip.LookupCached(context.Background(), geoipReader, geoipCache, peerAddr); gd != nil {
			lat = gd.Latitude
			lon = gd.Longitude
			if gd.City != "" {
				loc = gd.City
			} else if gd.CountryName != "" {
				loc = gd.CountryName
			}
		}
	}

	templates := []*ipcpb.StreamTemplate{
		{
			Id:    "live",
			Def:   &ipcpb.StreamDef{Name: "live", Realtime: false, StopSessions: false, Tags: []string{"live"}},
			Roles: []string{"ingest", "edge"},
			Caps:  []string{"ingest", "edge"},
		},
		{
			Id:    "vod",
			Def:   &ipcpb.StreamDef{Name: "vod", Realtime: false, StopSessions: false, Tags: []string{"vod"}},
			Roles: []string{"edge", "storage"},
			Caps:  []string{"edge", "storage"},
		},
		{
			Id:    "dvr",
			Def:   &ipcpb.StreamDef{Name: "dvr", Realtime: false, StopSessions: false, Tags: []string{"dvr"}},
			Roles: []string{"edge", "storage"},
			Caps:  []string{"edge", "storage"},
		},
		{
			Id:    "processing",
			Def:   &ipcpb.StreamDef{Name: "processing", Realtime: true, ProcessControlledRealtime: true, StopSessions: false, Tags: []string{"processing"}},
			Roles: []string{"edge", "storage"},
			Caps:  []string{"processing"},
		},
		{
			Id:    "pull",
			Def:   &ipcpb.StreamDef{Name: "pull", Realtime: false, StopSessions: false, Tags: []string{"pull"}},
			Roles: []string{"edge"},
			Caps:  []string{"edge"},
		},
	}

	var tlsBundle *ipcpb.TLSCertBundle
	var siteConfig *ipcpb.SiteConfig

	resolvedClusterID := clusterID
	if quartermasterClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		node, err := quartermasterClient.GetNodeByLogicalName(ctx, nodeID)
		cancel()
		if err == nil && node != nil {
			clusterResolved = true
			if node.GetCapacity() != nil {
				budget = capacityFromQuartermaster(node.GetCapacity())
				capacityResolved = true
			}
			if resolvedClusterID == "" {
				resolvedClusterID = strings.TrimSpace(node.GetClusterId())
			}
		}
	}
	if getNodeOwnerFn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		ownerResp, err := getNodeOwnerFn(ctx, nodeID)
		cancel()
		if err == nil && ownerResp != nil {
			ownerResolved = true
			ownerTenantID = strings.TrimSpace(ownerResp.GetOwnerTenantId())
			clusterResolved = true
			if resolvedClusterID == "" {
				resolvedClusterID = strings.TrimSpace(ownerResp.GetClusterId())
			}
		}
	}
	var isPlatformOfficial bool
	clusterTLSResolved := resolvedClusterID == "" && clusterResolved
	clusterClassResolved := clusterTLSResolved
	platformTLSResolved := clusterTLSResolved
	if resolvedClusterID != "" {
		rootDomain := platformRootDomain()
		slug := pkgdns.SanitizeLabel(resolvedClusterID)

		siteConfig = &ipcpb.SiteConfig{
			SiteAddress: fmt.Sprintf("*.%s.%s", slug, rootDomain),
			EdgeDomain:  pkgdns.EdgeNodeFQDN(nodeID, slug, rootDomain),
			PoolDomain:  fmt.Sprintf("edge.%s.%s", slug, rootDomain),
			AcmeEmail:   appconfig.Current().ACMEEmail,
		}

		if bundle, found, bundleErr := fetchClusterTLSBundleByClusterID(resolvedClusterID, rootDomain); bundleErr == nil {
			clusterTLSResolved = true
			if found {
				tlsBundle = bundle
			}
		}

		// Resolve cluster kind to decide whether to distribute the
		// platform-edge multi-SAN cert. Only platform_official clusters
		// receive it; third-party / marketplace / tenant-private edges
		// are excluded for trust-boundary reasons.
		if quartermasterClient != nil {
			cCtx, cCancel := context.WithTimeout(context.Background(), 5*time.Second)
			resp, cErr := quartermasterClient.GetCluster(cCtx, resolvedClusterID)
			cCancel()
			if cErr == nil && resp != nil && resp.GetCluster() != nil {
				clusterClassResolved = true
				isPlatformOfficial = resp.GetCluster().GetIsPlatformOfficial()
			}
		}
		if clusterClassResolved && !isPlatformOfficial {
			platformTLSResolved = true
		}
	}

	caBundle := readConfiguredCABundle()
	telemetry := buildEdgeTelemetryConfig(nodeID, resolvedClusterID, ownerTenantID)

	seed := &ipcpb.ConfigSeed{
		ProcessingMemoryReservation: processingReservationForSeed(nodeID),
		NodeId:                      nodeID,
		Latitude:                    lat,
		Longitude:                   lon,
		LocationName:                loc,
		Templates:                   templates,
		OperationalMode:             operationalMode,
		Tls:                         tlsBundle,
		Site:                        siteConfig,
		CaBundle:                    caBundle,
		TenantId:                    ownerTenantID,
		Telemetry:                   telemetry,
		FoghornBalancerBase:         FoghornBalancerBaseForNode(resolvedClusterID, nodeID),
		SeedVersion:                 0,
		Capacity:                    budget,
	}
	if tlsBundle != nil {
		seed.TlsBundles = []*ipcpb.TLSCertBundle{tlsBundle}
	}
	if isPlatformOfficial {
		extra, extraErr := fetchPlatformEdgeBundle()
		if extraErr == nil {
			platformTLSResolved = true
			if extra != nil {
				seed.TlsBundles = append(seed.TlsBundles, extra)
			}
		}
	}
	// Per-tenant TLS bundles: for every paying tenant subscribed to this
	// cluster, include their *.{tenant}.cdn.{root} cert. Best-effort;
	// missing certs (still pending issuance) are skipped silently and
	// reconciled on the next cycle.
	tenantBundles, removedTenantBundleIDs, tenantBundlesErr := fetchTenantBundles(resolvedClusterID)
	tenantTLSResolved := tenantBundlesErr == nil && clusterResolved
	if tenantBundlesErr == nil {
		seed.TlsBundles = append(seed.TlsBundles, tenantBundles...)
	}
	tlsResolved := clusterTLSResolved && clusterClassResolved && platformTLSResolved && tenantTLSResolved
	return seed, configSeedFallback{
		preserveCapacity:    !capacityResolved,
		preserveTenant:      !ownerResolved,
		preserveSite:        !clusterResolved,
		preserveTLS:         !tlsResolved,
		preserveTelemetry:   !ownerResolved || !clusterResolved,
		removedTLSBundleIDs: removedTenantBundleIDs,
	}
}

// composeConfigSeed is retained for pure callers and tests. Production send
// paths use composeConfigSeedCandidate plus SendConfigSeedWithFallback so the
// fallback base is read under the same row lock as persistence.
func composeConfigSeed(nodeID string, roles []string, peerAddr string, operationalMode ipcpb.NodeOperationalMode, clusterID string) *ipcpb.ConfigSeed {
	seed, fallback := composeConfigSeedCandidate(nodeID, roles, peerAddr, operationalMode, clusterID)
	lastGood, err := loadLastConfigSeed(context.Background(), nodeID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		logging.NewLogger().WithError(err).WithField("node_id", nodeID).Warn("Failed to load last durable ConfigSeed")
	}
	if lastGood != nil {
		return mergeConfigSeedFallback(seed, lastGood, fallback)
	}
	return seed
}

type configSeedFallback struct {
	preserveCapacity  bool
	preserveTenant    bool
	preserveSite      bool
	preserveTLS       bool
	preserveTelemetry bool
	// removedTLSBundleIDs contains authoritative Navigator found=false results.
	// Unlike a shorter Quartermaster list, these must delete durable last-good
	// material on the next seed.
	removedTLSBundleIDs map[string]struct{}
}

// mergeConfigSeedFallback preserves central-plane-derived fields from the
// last durably sent seed only when compose observed a central dependency
// failure. Locally derived identity, templates, mode, capability URL and the
// newly allocated version always win.
func mergeConfigSeedFallback(current, lastGood *ipcpb.ConfigSeed, fallback configSeedFallback) *ipcpb.ConfigSeed {
	if current == nil || lastGood == nil || current.GetNodeId() != lastGood.GetNodeId() {
		return current
	}
	merged := proto.CloneOf(lastGood)
	merged.NodeId = current.GetNodeId()
	merged.SeedVersion = current.GetSeedVersion()
	merged.OperationalMode = current.GetOperationalMode()
	merged.Templates = current.GetTemplates()
	if current.GetLatitude() != 0 || current.GetLongitude() != 0 || current.GetLocationName() != "" {
		merged.Latitude = current.GetLatitude()
		merged.Longitude = current.GetLongitude()
		merged.LocationName = current.GetLocationName()
	}
	if !fallback.preserveTenant {
		merged.TenantId = current.GetTenantId()
	}
	if !fallback.preserveSite {
		merged.Site = current.GetSite()
	}
	if !fallback.preserveTLS {
		merged.Tls = current.GetTls()
	}
	merged.TlsBundles = mergeConfigSeedTLSBundles(
		current.GetTlsBundles(), lastGood.GetTlsBundles(), fallback.preserveTLS, fallback.removedTLSBundleIDs, time.Now(),
	)
	if len(current.GetCaBundle()) > 0 {
		merged.CaBundle = current.GetCaBundle()
	}
	if !fallback.preserveTelemetry {
		merged.Telemetry = current.GetTelemetry()
	}
	if lastGood.GetCapacity() == nil || (!fallback.preserveCapacity && current.GetCapacity().GetRevision() >= lastGood.GetCapacity().GetRevision()) {
		merged.Capacity = current.GetCapacity()
	}
	if current.GetFoghornBalancerBase() != "" {
		merged.FoghornBalancerBase = current.GetFoghornBalancerBase()
	}
	return merged
}

// mergeConfigSeedTLSBundles treats a shorter tenant-authority list as an
// incomplete control-plane view, not an edge credential revocation. Current
// material always wins by bundle ID; an omitted tenant bundle remains local
// only through its certificate validity bound. Explicit subscription removal
// first withdraws that cluster's Navigator DNS membership, so retaining the
// no-longer-routed credential until expiry preserves outage tolerance without
// preserving traffic authority. On a broader TLS resolution failure, the same
// rule also preserves missing non-tenant bundles from the durable seed.
func mergeConfigSeedTLSBundles(current, lastGood []*ipcpb.TLSCertBundle, preserveAll bool, authoritativeRemovals map[string]struct{}, now time.Time) []*ipcpb.TLSCertBundle {
	merged := make([]*ipcpb.TLSCertBundle, 0, len(current)+len(lastGood))
	seen := make(map[string]struct{}, len(current)+len(lastGood))
	for _, bundle := range current {
		if bundle == nil || strings.TrimSpace(bundle.GetBundleId()) == "" {
			continue
		}
		bundleID := bundle.GetBundleId()
		if _, duplicate := seen[bundleID]; duplicate {
			continue
		}
		seen[bundleID] = struct{}{}
		merged = append(merged, bundle)
	}
	for _, bundle := range lastGood {
		if bundle == nil {
			continue
		}
		bundleID := strings.TrimSpace(bundle.GetBundleId())
		if bundleID == "" {
			continue
		}
		if _, present := seen[bundleID]; present {
			continue
		}
		if _, removed := authoritativeRemovals[bundleID]; removed {
			continue
		}
		validTenantAuthority := strings.HasPrefix(bundleID, "tenant:") && bundle.GetExpiresAt() > now.Unix()
		if !preserveAll && !validTenantAuthority {
			continue
		}
		seen[bundleID] = struct{}{}
		merged = append(merged, bundle)
	}
	return merged
}

// fetchTenantBundles queries Quartermaster for the paying tenants
// subscribed to clusterID, then pulls each tenant's TLS bundle from
// Navigator. During an alias transition Navigator may return the last-good
// bundle; its SANs, not Quartermaster's replacement label, remain the serving
// authority until the replacement certificate is issued and applied.
func fetchTenantBundles(clusterID string) ([]*ipcpb.TLSCertBundle, map[string]struct{}, error) {
	if clusterID == "" {
		return nil, nil, nil
	}
	if quartermasterClient == nil || navigatorClient == nil {
		return nil, nil, errors.New("tenant TLS authority is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := quartermasterClient.ListAliasedTenantsForCluster(ctx, clusterID)
	if err != nil {
		return nil, nil, err
	}
	if resp == nil || len(resp.GetTenants()) == 0 {
		return nil, nil, nil
	}
	rootDomain := platformRootDomain()
	tenantZoneLabel := pkgdns.TenantAliasZoneLabel
	return collectTenantBundles(resp.GetTenants(), tenantZoneLabel, rootDomain, func(bundleID string) (*dnspb.GetTLSBundleResponse, error) {
		certCtx, certCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer certCancel()
		return navigatorClient.GetTLSBundle(certCtx, &dnspb.GetTLSBundleRequest{BundleId: bundleID})
	})
}

func collectTenantBundles(tenants []*quartermasterpb.AliasedTenantRef, tenantZoneLabel, rootDomain string, fetch func(string) (*dnspb.GetTLSBundleResponse, error)) ([]*ipcpb.TLSCertBundle, map[string]struct{}, error) {
	out := make([]*ipcpb.TLSCertBundle, 0, len(tenants))
	authoritativeRemovals := make(map[string]struct{})
	for _, ref := range tenants {
		bundleID := "tenant:" + ref.GetTenantId()
		certResp, certErr := fetch(bundleID)
		if certErr != nil {
			return nil, nil, certErr
		}
		found, presenceErr := navigatorTLSBundleFound(certResp)
		if presenceErr != nil {
			return nil, nil, fmt.Errorf("tenant TLS bundle %s: %w", bundleID, presenceErr)
		}
		if !found {
			authoritativeRemovals[bundleID] = struct{}{}
			continue
		}
		siteAddresses, addressErr := tenantBundleSiteAddresses(certResp.GetDomains(), tenantZoneLabel, rootDomain)
		if addressErr != nil {
			return nil, nil, fmt.Errorf("tenant TLS bundle %s: %w", bundleID, addressErr)
		}
		out = append(out, &ipcpb.TLSCertBundle{
			CertPem:       certResp.GetCertPem(),
			KeyPem:        certResp.GetKeyPem(),
			Domain:        strings.Join(siteAddresses, ","),
			ExpiresAt:     certResp.GetExpiresAt(),
			BundleId:      bundleID,
			SiteAddresses: siteAddresses,
			Version:       certResp.GetVersion(),
		})
	}
	return out, authoritativeRemovals, nil
}

func tenantBundleSiteAddresses(domains []string, tenantZoneLabel, rootDomain string) ([]string, error) {
	tenantZoneLabel = strings.Trim(strings.ToLower(strings.TrimSpace(tenantZoneLabel)), ".")
	rootDomain = strings.Trim(strings.ToLower(strings.TrimSpace(rootDomain)), ".")
	if tenantZoneLabel == "" || rootDomain == "" {
		return nil, errors.New("tenant alias zone is empty")
	}
	suffix := "." + tenantZoneLabel + "." + rootDomain
	domainSet := make(map[string]struct{}, len(domains))
	for _, domain := range domains {
		domain = strings.Trim(strings.ToLower(strings.TrimSpace(domain)), ".")
		if domain != "" {
			domainSet[domain] = struct{}{}
		}
	}
	var apex string
	for domain := range domainSet {
		if strings.HasPrefix(domain, "*.") || !strings.HasSuffix(domain, suffix) {
			continue
		}
		label := strings.TrimSuffix(domain, suffix)
		if label == "" || strings.Contains(label, ".") {
			continue
		}
		if _, covered := domainSet["*."+domain]; !covered {
			continue
		}
		if apex != "" && apex != domain {
			return nil, errors.New("bundle contains multiple tenant alias authorities")
		}
		apex = domain
	}
	if apex == "" {
		return nil, errors.New("bundle does not contain an alias apex/wildcard SAN pair")
	}
	wildcard := "*." + apex
	additional := make([]string, 0, len(domainSet)-2)
	for domain := range domainSet {
		if domain != apex && domain != wildcard {
			additional = append(additional, domain)
		}
	}
	sort.Strings(additional)
	return append([]string{apex, wildcard}, additional...), nil
}

// fetchPlatformEdgeBundle pulls the platform-edge multi-SAN cert from
// Navigator. Returns nil if Navigator is unavailable or the cert hasn't
// been issued yet. Caller is responsible for deciding which nodes
// receive this bundle (only platform_official cluster edges).
func fetchPlatformEdgeBundle() (*ipcpb.TLSCertBundle, error) {
	if navigatorClient == nil {
		return nil, errors.New("platform edge TLS authority is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := navigatorClient.GetTLSBundle(ctx, &dnspb.GetTLSBundleRequest{
		BundleId: "platform:edge-multi",
	})
	if err != nil {
		return nil, err
	}
	found, presenceErr := navigatorTLSBundleFound(resp)
	if presenceErr != nil {
		return nil, presenceErr
	}
	if !found {
		return nil, nil
	}
	rootDomain := platformRootDomain()
	return &ipcpb.TLSCertBundle{
		CertPem:       resp.GetCertPem(),
		KeyPem:        resp.GetKeyPem(),
		Domain:        strings.Join(resp.GetDomains(), ","),
		ExpiresAt:     resp.GetExpiresAt(),
		BundleId:      "platform:edge-multi",
		SiteAddresses: platformEdgeSiteAddresses(rootDomain),
		Version:       resp.GetVersion(),
	}, nil
}

// platformEdgeSiteAddresses returns the 5 hostnames the platform-edge
// multi-SAN cert covers. Helmsman renders one Caddy site block bound
// to these names.
func platformEdgeSiteAddresses(rootDomain string) []string {
	return []string{
		"edge." + rootDomain,
		"edge-ingest." + rootDomain,
		"edge-egress." + rootDomain,
		"edge-storage." + rootDomain,
		"edge-processing." + rootDomain,
	}
}

// FoghornBalancerBase is the exported entry-point for callers outside this
// package (e.g. the trigger handler returning balance: URIs from STREAM_SOURCE
// for pull+ streams).
func FoghornBalancerBase(clusterID string) string {
	return foghornBalancerBase(clusterID)
}

// foghornBalancerBase addresses the serving control cell's public Foghorn pool.
// A private media cluster has no independent Foghorn deployment; its identity
// belongs in the signed capability, not in the transport hostname.
func foghornBalancerBase(clusterID string) string {
	settings := appconfig.Current()
	if v := settings.PublicBaseURL; v != "" {
		return v
	}
	if isLocalBuildEnv() {
		if v := settings.FoghornURL; v != "" {
			return v
		}
		if h := settings.AdvertiseHost; h != "" {
			return fmt.Sprintf("http://%s:18008", h)
		}
	}
	if cellID := strings.TrimSpace(settings.MediaAuthorityCellID); cellID != "" {
		clusterID = cellID
	} else if servingClusterID := strings.TrimSpace(settings.ClusterID); servingClusterID != "" {
		clusterID = servingClusterID
	}
	if clusterID != "" {
		rootDomain := platformRootDomain()
		clusterSlug := pkgdns.SanitizeLabel(clusterID)
		if clusterSlug != "" && rootDomain != "" {
			if fqdn, ok := pkgdns.ServiceFQDN("foghorn", clusterSlug+"."+rootDomain); ok && fqdn != "" {
				return "https://" + fqdn
			}
		}
	}
	if v := settings.FoghornURL; v != "" {
		return v
	}
	if h := settings.AdvertiseHost; h != "" {
		return fmt.Sprintf("https://%s:18008", h)
	}
	return "http://foghorn:18008"
}

func isLocalBuildEnv() bool {
	switch strings.ToLower(appconfig.Current().BuildEnv) {
	case "dev", "development", "local", "test":
		return true
	default:
		return false
	}
}

type edgeTelemetryClaims struct {
	NodeID    string `json:"node_id"`
	ClusterID string `json:"cluster_id"`
	TenantID  string `json:"tenant_id,omitempty"`
	Role      string `json:"role"`
	VMAccess  struct {
		MetricsExtraLabels []string `json:"metrics_extra_labels"`
	} `json:"vm_access"`
	jwt.RegisteredClaims
}

func buildEdgeTelemetryConfig(nodeID, clusterID, tenantID string) *commonpb.EdgeTelemetryConfig {
	nodeID = strings.TrimSpace(nodeID)
	clusterID = strings.TrimSpace(clusterID)
	if nodeID == "" || clusterID == "" {
		return nil
	}
	writeURL := edgeTelemetryWriteURL(clusterID)
	if writeURL == "" {
		return nil
	}
	token, expiresAt, err := mintEdgeTelemetryToken(nodeID, clusterID, tenantID)
	if err != nil {
		logging.NewLogger().WithError(err).WithFields(logging.Fields{
			"node_id":    nodeID,
			"cluster_id": clusterID,
		}).Warn("Failed to mint edge telemetry token")
		return nil
	}
	return &commonpb.EdgeTelemetryConfig{
		Enabled:     true,
		WriteUrl:    writeURL,
		BearerToken: token,
		ExpiresAt:   expiresAt.Format(time.RFC3339),
	}
}

func edgeTelemetryWriteURL(clusterID string) string {
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return ""
	}
	clusterSlug := pkgdns.SanitizeLabel(clusterID)
	rootDomain := platformRootDomain()
	if getClusterFn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		cluster, err := getClusterFn(ctx, clusterID)
		cancel()
		if err == nil && cluster != nil {
			if slug := pkgdns.ClusterSlug(clusterID, cluster.GetClusterName()); slug != "" {
				clusterSlug = slug
			}
			if baseURL := pkgdns.NormalizeDomainScope(cluster.GetBaseUrl()); baseURL != "" {
				rootDomain = baseURL
			}
		}
	}
	if clusterSlug == "" || rootDomain == "" {
		return ""
	}
	fqdn, ok := pkgdns.ServiceFQDN("telemetry", clusterSlug+"."+rootDomain)
	if !ok || fqdn == "" {
		return ""
	}
	return "https://" + fqdn + "/api/v1/write"
}

func mintEdgeTelemetryToken(nodeID, clusterID, tenantID string) (string, time.Time, error) {
	privateKey, err := parseEdgeTelemetryPrivateKey()
	if err != nil {
		return "", time.Time{}, err
	}
	now := time.Now().UTC()
	expiresAt := now.Add(edgeTelemetryTokenTTL)
	claims := edgeTelemetryClaims{
		NodeID:    nodeID,
		ClusterID: clusterID,
		TenantID:  strings.TrimSpace(tenantID),
		Role:      "edge_metrics_write",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "foghorn",
			Subject:   "edge/" + nodeID,
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now.Add(-1 * time.Minute)),
			ExpiresAt: jwt.NewNumericDate(expiresAt),
		},
	}
	claims.VMAccess.MetricsExtraLabels = []string{"frameworks_node=" + nodeID}
	token := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	signed, err := token.SignedString(privateKey)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign telemetry token: %w", err)
	}
	return signed, expiresAt, nil
}

func parseEdgeTelemetryPrivateKey() (*ecdsa.PrivateKey, error) {
	encoded := appconfig.Current().EdgeTelemetryJWTPrivateKeyPEMB64
	if encoded == "" {
		return nil, fmt.Errorf("EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64 is not set")
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode telemetry private key: %w", err)
	}
	block, _ := pem.Decode(decoded)
	if block == nil {
		return nil, fmt.Errorf("decode telemetry private key PEM: no PEM block found")
	}
	if key, parseErr := x509.ParseECPrivateKey(block.Bytes); parseErr == nil {
		return key, nil
	}
	keyAny, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse telemetry private key: %w", err)
	}
	key, ok := keyAny.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("telemetry private key is %T, expected ECDSA", keyAny)
	}
	return key, nil
}

func resolveClusterTLSBundle(nodeID string) *ipcpb.TLSCertBundle {
	bundle, found, err := fetchClusterTLSBundle(nodeID)
	if err != nil || !found {
		return nil
	}
	return bundle
}

func SendLocalConfigSeed(nodeID string, seed *ipcpb.ConfigSeed) error {
	if seed == nil {
		return fmt.Errorf("nil ConfigSeed")
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	state.DefaultManager().SetNodeCapacity(nodeID, seed.GetCapacity())
	msg := &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_ConfigSeed{ConfigSeed: seed},
		SentAt:  timestamppb.Now(),
	}
	if err := sendConnCredential(nodeID, c, msg); err != nil {
		return err
	}
	c.telemetryExpiresAt.Store(telemetryExpiryUnix(seed))
	return nil
}

func SendLocalBalancerCapabilityUpdate(nodeID string, update *ipcpb.BalancerCapabilityUpdate) error {
	if update == nil {
		return fmt.Errorf("nil BalancerCapabilityUpdate")
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	return sendConnCredential(nodeID, c, &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_BalancerCapabilityUpdate{BalancerCapabilityUpdate: update},
		SentAt:  timestamppb.Now(),
	})
}

// SendConfigSeed sends a ConfigSeed to the given node, relaying via HA if needed.
func SendConfigSeed(nodeID string, seed *ipcpb.ConfigSeed) error {
	persistCtx, persistCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_, persistErr := allocateAndPersistConfigSeed(persistCtx, nodeID, seed)
	persistCancel()
	if persistErr != nil {
		return persistErr
	}
	err := SendLocalConfigSeed(nodeID, seed)
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil || seed == nil {
		return ErrNotConnected
	}
	return relayFailure(err, commandRelay.forward(context.Background(), &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_ConfigSeed{ConfigSeed: seed},
	}))
}

// SendConfigSeedWithFallback merges outage-preserved fields from the latest
// durable seed while holding the node's ConfigSeed row lock, then sends that
// exact committed payload. A concurrent producer therefore cannot be rolled
// back by a stale pre-transaction fallback clone.
func SendConfigSeedWithFallback(nodeID string, seed *ipcpb.ConfigSeed, fallback configSeedFallback) error {
	if seed == nil {
		return fmt.Errorf("nil ConfigSeed")
	}
	persistCtx, persistCancel := context.WithTimeout(context.Background(), 3*time.Second)
	persisted, persistErr := prepareAndPersistConfigSeed(persistCtx, nodeID, func(latest *ipcpb.ConfigSeed) (*ipcpb.ConfigSeed, error) {
		candidate := proto.CloneOf(seed)
		if latest != nil {
			candidate = mergeConfigSeedFallback(candidate, latest, fallback)
		}
		return candidate, nil
	})
	persistCancel()
	if persistErr != nil {
		return persistErr
	}
	proto.Reset(seed)
	proto.Merge(seed, persisted)
	state.DefaultManager().SetNodeCapacity(nodeID, seed.GetCapacity())
	err := SendLocalConfigSeed(nodeID, seed)
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	return relayFailure(err, commandRelay.forward(context.Background(), &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_ConfigSeed{ConfigSeed: seed},
	}))
}

// SendDesiredStateUpdate sends an update with attemptID as the message's
// request_id, which Helmsman echoes on its result, on the node's connection
// this replica holds. It is never relayed: a relayed update can reach the node
// after a newer one, so only the replica that holds the connection sends.
func SendDesiredStateUpdate(nodeID, attemptID string, update *ipcpb.DesiredStateUpdate) error {
	return SendLocalDesiredStateUpdate(nodeID, attemptID, update)
}

// SendLocalDesiredStateUpdate sends an update on the node's connection this
// replica holds, stamped with that connection's update connection ID.
func SendLocalDesiredStateUpdate(nodeID, attemptID string, update *ipcpb.DesiredStateUpdate) error {
	if update == nil {
		return fmt.Errorf("nil DesiredStateUpdate")
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		if updateIncludesMist(update) {
			return connMistUpdateHold(nodeID, nil)
		}
		return ErrNotConnected
	}
	stamped := proto.CloneOf(update)
	stamped.ConnectionId = c.updateConnectionID
	msg := &ipcpb.ControlMessage{
		RequestId: attemptID,
		Payload:   &ipcpb.ControlMessage_DesiredStateUpdate{DesiredStateUpdate: stamped},
		SentAt:    timestamppb.Now(),
	}
	if updateIncludesMist(update) {
		return sendMistUpdate(nodeID, c, msg)
	}
	logNodeUpdateSend(nodeID, c, msg)
	return c.stream.Send(msg)
}

// NodeConnectedHere reports whether this replica holds the node's control
// connection, so an update it sends there carries its attempt ID.
func NodeConnectedHere(nodeID string) bool {
	if registry == nil {
		return false
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	return registry.conns[nodeID] != nil
}

// NodeUpdateResultsUnusable reports whether the node's connection this replica
// holds registered without a usable update result queue.
func NodeUpdateResultsUnusable(nodeID string) bool {
	if registry == nil {
		return false
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	c := registry.conns[nodeID]
	return c != nil && c.updateResultsUnusable
}

func SendLocalPushOperationalMode(nodeID string, mode ipcpb.NodeOperationalMode) error {
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}

	// Helmsman sidecar does NOT merge ConfigSeeds; ApplySeed overwrites lastSeed.
	// Send a full seed to avoid wiping previously seeded fields.
	seed, fallback := composeConfigSeedCandidate(nodeID, nil, c.peerAddr, mode, "")
	return SendConfigSeedWithFallback(nodeID, seed, fallback)
}

// PushOperationalMode sends a ConfigSeed with the specified operational mode to the node,
// relaying via HA if needed.
func PushOperationalMode(nodeID string, mode ipcpb.NodeOperationalMode) error {
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	peerAddr := ""
	if c != nil {
		peerAddr = c.peerAddr
	}
	seed, fallback := composeConfigSeedCandidate(nodeID, nil, peerAddr, mode, "")
	return SendConfigSeedWithFallback(nodeID, seed, fallback)
}

// processModeChangeRequest handles an upstream mode change request from Helmsman.
// Validates the mode and applies it via the existing SetNodeOperationalMode + PushOperationalMode path.
func processModeChangeRequest(req *ipcpb.ModeChangeRequest, nodeID string, _ ipcpb.HelmsmanControl_ConnectServer, log logging.Logger) {
	if req == nil {
		return
	}

	protoMode := req.GetRequestedMode()
	if protoMode == ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_UNSPECIFIED {
		protoMode = ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL
	}

	log.WithFields(logging.Fields{
		"node_id":        nodeID,
		"requested_mode": protoMode.String(),
		"reason":         req.GetReason(),
	}).Info("Received mode change request from Helmsman")

	var stateMode state.NodeOperationalMode
	switch protoMode {
	case ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_DRAINING:
		stateMode = state.NodeModeDraining
	case ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_MAINTENANCE:
		stateMode = state.NodeModeMaintenance
	default:
		stateMode = state.NodeModeNormal
	}

	setBy := "helmsman:" + req.GetReason()
	if err := state.DefaultManager().SetNodeOperationalMode(context.Background(), nodeID, stateMode, setBy); err != nil {
		log.WithError(err).WithField("node_id", nodeID).Error("Failed to set operational mode from Helmsman request")
		return
	}

	if err := PushOperationalMode(nodeID, protoMode); err != nil {
		log.WithError(err).WithField("node_id", nodeID).Warn("Failed to push operational mode back to node")
	}
}

// UpdateResultDelivery is how an update result arrived. AttemptID is the
// request_id the node echoed from its update, and DeliveryID names the node's
// durable outbox row, the same on every resend. Either can be empty.
type UpdateResultDelivery struct {
	AttemptID, DeliveryID string
}

// ProcessUpdateApplyResult records the outcome of an update that was sent
// without an attempt ID, delivered without a delivery ID.
func ProcessUpdateApplyResult(result *ipcpb.UpdateApplyResult, fallbackNodeID string, log logging.Logger) error {
	return ProcessDeliveredUpdateApplyResult(result, UpdateResultDelivery{}, fallbackNodeID, log)
}

// ProcessDeliveredUpdateApplyResult records a node's component update outcome.
// Every result is saved in node_update_results first, also one that matches
// no saved update. persistErr is set when the result or the update state could
// not be read or written, so the result must be delivered again; a result that
// matches nothing is final.
func ProcessDeliveredUpdateApplyResult(result *ipcpb.UpdateApplyResult, delivery UpdateResultDelivery, fallbackNodeID string, log logging.Logger) (persistErr error) {
	if result == nil {
		return
	}
	nodeID := strings.TrimSpace(fallbackNodeID)
	payloadNodeID := strings.TrimSpace(result.GetNodeId())
	if nodeID == "" {
		nodeID = payloadNodeID
	}
	if nodeID == "" {
		return
	}
	if payloadNodeID != "" && fallbackNodeID != "" && payloadNodeID != fallbackNodeID {
		if log != nil {
			log.WithFields(logging.Fields{
				"stream_node_id":  fallbackNodeID,
				"payload_node_id": payloadNodeID,
			}).Warn("Rejected node update apply result for a different stream identity")
		}
		return recordUpdateResult(nodeID, delivery, result, "other_node")
	}
	failed := false
	sawComponent := false
	var details []string
	expectedVersions := make(map[string]string)
	for _, component := range result.GetComponents() {
		if component == nil {
			continue
		}
		sawComponent = true
		if !component.GetSuccess() {
			failed = true
		}
		if component.GetDetail() != "" {
			details = append(details, fmt.Sprintf("%s: %s", component.GetComponent(), component.GetDetail()))
		}
		if component.GetSuccess() {
			name := strings.ToLower(strings.TrimSpace(component.GetComponent()))
			version := strings.TrimSpace(component.GetVersion())
			if name != "" {
				expectedVersions[name] = version
			}
		}
	}
	phase := "idle"
	lastError := ""
	targetRelease := strings.TrimSpace(result.GetTargetRelease())
	updateState, foundUpdateState, updateStateErr := currentNodeUpdateState(nodeID)
	if updateStateErr != nil {
		if log != nil {
			log.WithError(updateStateErr).WithField("node_id", nodeID).Warn("Rejected node update apply result because update state could not be loaded")
		}
		return fmt.Errorf("load node update state: %w", updateStateErr)
	}
	// A result echoes the attempt ID of its update, so it ends only that
	// attempt. A result without one is of an update sent without one, relayed
	// or started by a replica below update feature level 1, and ends only an
	// update saved without one; the release and components then decide.
	if !foundUpdateState || updateState.TargetRelease == "" || targetRelease == "" || targetRelease != updateState.TargetRelease ||
		!updatePhaseAcceptsApplyResult(updateState.Phase) || !resultIsForComponents(result, updateState.ExpectedComponents) ||
		delivery.AttemptID != updateState.AttemptID {
		if log != nil {
			log.WithFields(logging.Fields{
				"node_id":                nodeID,
				"result_target_release":  targetRelease,
				"current_target_release": updateState.TargetRelease,
				"current_phase":          updateState.Phase,
				"state_found":            foundUpdateState,
				"result_attempt_id":      delivery.AttemptID,
				"current_attempt_id":     updateState.AttemptID,
			}).Warn("Rejected node update apply result without matching persisted update state")
		}
		return recordUpdateResult(nodeID, delivery, result, "unmatched")
	}
	if err := recordUpdateResult(nodeID, delivery, result, "matched"); err != nil {
		return err
	}
	if err := recordMistUnchanged(nodeID, delivery.AttemptID, result); err != nil {
		return err
	}
	_, appliedMist := expectedVersions["mist"]
	_, appliedHelmsman := expectedVersions["helmsman"]
	if !sawComponent || failed {
		phase = "failed"
		lastError = strings.Join(details, "; ")
		if lastError == "" && !sawComponent {
			lastError = "no component results"
		}
	} else if appliedMist && updatePhaseNeedsMistWarmup(updateState.Phase) {
		phase = "warming"
		if updatePhaseRestoresRouting(updateState.Phase) {
			phase = "warming_restore"
		}
		warmup := SavedNodeUpdate{
			TargetRelease: targetRelease, Phase: phase, LastError: lastError,
			Deadline: time.Now().Add(updateWarmupTimeout).Truncate(time.Microsecond), ExpectedComponents: expectedVersions,
		}
		if err := saveUpdateResult(nodeID, updateState, warmup); err != nil {
			if log != nil {
				log.WithError(err).WithField("node_id", nodeID).Warn("Failed to persist node update warmup phase")
			}
			return fmt.Errorf("persist node update warmup phase: %w", err)
		}
		attempt := updateWarmups.begin(nodeID)
		go completeUpdateWarmup(nodeID, warmup, time.Now(), attempt, log)
		if log != nil {
			log.WithFields(logging.Fields{
				"node_id":        nodeID,
				"target_release": targetRelease,
				"phase":          phase,
			}).Info("Processed node update apply result")
		}
		return
	} else if appliedHelmsman {
		// Helmsman reports a successful self-update before it execs the new
		// binary, so success only means the swap was staged. The update is
		// complete once the new Helmsman reconnects and reports the target
		// versions; the reconciler finishes this warmup or records it failed
		// when the deadline passes without a reconnect.
		phase = "warming"
		if updatePhaseRestoresRouting(updateState.Phase) {
			phase = "warming_restore"
		}
		if err := saveUpdateResult(nodeID, updateState, SavedNodeUpdate{
			TargetRelease: targetRelease, Phase: phase, LastError: lastError,
			Deadline: time.Now().Add(HelmsmanReconnectTimeout), ExpectedComponents: expectedVersions,
		}); err != nil {
			if log != nil {
				log.WithError(err).WithField("node_id", nodeID).Warn("Failed to persist node update reconnect phase")
			}
			return fmt.Errorf("persist node update reconnect phase: %w", err)
		}
		if log != nil {
			log.WithFields(logging.Fields{
				"node_id":        nodeID,
				"target_release": targetRelease,
				"phase":          phase,
			}).Info("Processed node update apply result")
		}
		return
	} else if updatePhaseRestoresRouting(updateState.Phase) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := applyUpdateNodeMode(ctx, nodeID, state.NodeModeNormal); err != nil && log != nil {
			log.WithError(err).WithField("node_id", nodeID).Warn("Failed to return node to normal mode after update")
		}
		cancel()
	}
	if err := saveUpdateResult(nodeID, updateState, SavedNodeUpdate{TargetRelease: targetRelease, Phase: phase, LastError: lastError}); err != nil {
		if log != nil {
			log.WithError(err).WithField("node_id", nodeID).Warn("Failed to persist node update result")
		}
		return fmt.Errorf("persist node update result: %w", err)
	}
	if log != nil {
		log.WithFields(logging.Fields{
			"node_id":        nodeID,
			"target_release": targetRelease,
			"phase":          phase,
		}).Info("Processed node update apply result")
	}
	return nil
}

// updateResultComponent is one component of a saved update result.
type updateResultComponent struct {
	Component       string `json:"component"`
	Version         string `json:"version"`
	Success         bool   `json:"success"`
	Detail          string `json:"detail,omitempty"`
	ProvenUnchanged bool   `json:"proven_unchanged,omitempty"`
}

// recordMistUnchanged records, once per attempt, that the attempt's Mist
// update failed and Helmsman proved it changed nothing on the node, which
// lets the reconciler send Mist again by itself after a bounded wait. Its
// error makes the node deliver the result again.
func recordMistUnchanged(nodeID, attemptID string, result *ipcpb.UpdateApplyResult) error {
	if db == nil || attemptID == "" {
		return nil
	}
	proven := false
	for _, component := range result.GetComponents() {
		if IsMistComponent(component.GetComponent()) {
			proven = !component.GetSuccess() && component.GetProvenUnchanged()
		}
	}
	if !proven {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := foghorndb.New(db).RecordNodeMistUnchanged(ctx, foghorndb.RecordNodeMistUnchangedParams{NodeID: nodeID, AttemptID: attemptID}); err != nil {
		return fmt.Errorf("save that the Mist update changed nothing: %w", err)
	}
	return nil
}

// recordUpdateResult saves a delivered result with how it was handled. Its
// error makes the node deliver the result again.
func recordUpdateResult(nodeID string, delivery UpdateResultDelivery, result *ipcpb.UpdateApplyResult, outcome string) error {
	if db == nil {
		return nil
	}
	components := make([]updateResultComponent, 0, len(result.GetComponents()))
	for _, component := range result.GetComponents() {
		if component == nil {
			continue
		}
		components = append(components, updateResultComponent{
			Component: component.GetComponent(), Version: component.GetVersion(),
			Success: component.GetSuccess(), Detail: component.GetDetail(), ProvenUnchanged: component.GetProvenUnchanged(),
		})
	}
	encoded, err := json.Marshal(components)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := foghorndb.New(db).RecordNodeUpdateResult(ctx, foghorndb.RecordNodeUpdateResultParams{
		NodeID: nodeID, DeliveryID: delivery.DeliveryID, AttemptID: delivery.AttemptID,
		TargetRelease: strings.TrimSpace(result.GetTargetRelease()), Components: string(encoded),
		Outcome: outcome, ReplicaID: GetInstanceID(),
	}); err != nil {
		return fmt.Errorf("save node update result: %w", err)
	}
	return nil
}

// HelmsmanReconnectTimeout bounds how long a node may stay disconnected after
// a successful Helmsman self-update before the update is recorded as failed.
// It stays below the node-state eviction grace so the reconciler still sees
// the disconnected node when the deadline passes.
var HelmsmanReconnectTimeout = 2 * time.Minute

// HelmsmanReconnectFailure is the update failure recorded for a node whose new
// Helmsman did not reconnect before HelmsmanReconnectTimeout.
const HelmsmanReconnectFailure = "helmsman did not reconnect after self-update"

// UpdateOrchestratorModeSetter marks operational modes set by the edge update
// flow. Only modes it set may be lifted by that flow; operator modes are kept.
const UpdateOrchestratorModeSetter = "update-orchestrator"

var (
	updateWarmupTimeout = 90 * time.Second
	updateWarmupTick    = 5 * time.Second
	updateWarmups       = &updateWarmupAttempts{current: make(map[string]uint64)}

	// applyUpdateNodeMode records a node mode chosen by the update flow and
	// pushes it to the node's Helmsman. A mode saved since it was read, such as
	// an operator's, stays, and nothing is pushed.
	applyUpdateNodeMode = func(ctx context.Context, nodeID string, mode state.NodeOperationalMode) error {
		applied, err := state.DefaultManager().SetNodeOperationalModeForUpdateFlow(ctx, nodeID, mode, UpdateOrchestratorModeSetter)
		if err != nil || !applied {
			return err
		}
		return PushOperationalMode(nodeID, protoNodeOperationalMode(mode))
	}
)

// updateWarmupAttempts serializes warmup watchers per node. Every apply result
// starts a new watcher; only the newest may fence or complete, so a watcher
// whose deadline was set by an earlier result cannot fence a node whose later
// result has already warmed up.
type updateWarmupAttempts struct {
	mu      sync.Mutex
	next    uint64
	current map[string]uint64
}

func (a *updateWarmupAttempts) begin(nodeID string) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.next++
	a.current[nodeID] = a.next
	return a.next
}

func (a *updateWarmupAttempts) isCurrent(nodeID string, attempt uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.current[nodeID] == attempt
}

func protoNodeOperationalMode(mode state.NodeOperationalMode) ipcpb.NodeOperationalMode {
	switch mode {
	case state.NodeModeDraining:
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_DRAINING
	case state.NodeModeMaintenance:
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_MAINTENANCE
	default:
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL
	}
}

// NodeFencedByUpdateOrchestrator reports whether the node's maintenance mode
// was set by the update flow (a failed warmup) rather than by an operator.
func NodeFencedByUpdateOrchestrator(nodeID string) bool {
	node := state.DefaultManager().GetNodeState(nodeID)
	return node != nil && node.OperationalMode == state.NodeModeMaintenance && node.OperationalModeSetBy == UpdateOrchestratorModeSetter
}

// completeUpdateWarmup follows the warm-up that was saved as warmup. It ends or
// fails only that warm-up: every save is conditional on it, and the node is
// fenced only after its failure was saved.
func completeUpdateWarmup(nodeID string, warmup SavedNodeUpdate, notBefore time.Time, attempt uint64, log logging.Logger) {
	targetRelease, expectedVersions := warmup.TargetRelease, warmup.ExpectedComponents
	deadline := time.Now().Add(updateWarmupTimeout)
	ticker := time.NewTicker(updateWarmupTick)
	defer ticker.Stop()
	fail := func(reason, message string) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		saved, err := SaveNodeUpdateStateIfUnchanged(ctx, nodeID, warmup, SavedNodeUpdate{TargetRelease: targetRelease, Phase: "failed", LastError: reason})
		if err != nil && log != nil {
			log.WithError(err).WithField("node_id", nodeID).Warn(message)
		}
		if saved {
			fenceNodeAfterUpdateWarmupFailure(nodeID, log)
		}
	}

	for {
		if !updateWarmups.isCurrent(nodeID, attempt) {
			if log != nil {
				log.WithFields(logging.Fields{
					"node_id":        nodeID,
					"target_release": targetRelease,
				}).Info("Stopped node update warmup superseded by a newer apply result")
			}
			return
		}
		current, found, err := currentNodeUpdateState(nodeID)
		if err != nil {
			fail(err.Error(), "Failed to persist node update warmup state lookup failure")
			if log != nil {
				log.WithError(err).WithField("node_id", nodeID).Warn("Failed to load node update warmup state")
			}
			return
		}
		if !found {
			if log != nil {
				log.WithField("node_id", nodeID).Warn("Stopped node update warmup because update state is missing")
			}
			return
		}
		if current.TargetRelease != "" && current.TargetRelease != targetRelease {
			if log != nil {
				log.WithFields(logging.Fields{
					"node_id":                nodeID,
					"warmup_target_release":  targetRelease,
					"current_target_release": current.TargetRelease,
				}).Warn("Stopped node update warmup after target changed")
			}
			return
		}
		if !warmupCanComplete(current, expectedVersions) {
			if log != nil {
				log.WithFields(logging.Fields{
					"node_id":        nodeID,
					"target_release": targetRelease,
					"current_phase":  current.Phase,
				}).Info("Stopped node update warmup after another update state was saved")
			}
			return
		}
		if ok, reason, err := CompleteUpdateWarmupIfReady(context.Background(), nodeID, targetRelease, expectedVersions, notBefore, log); err != nil {
			fail(err.Error(), "Failed to persist node update warmup failure")
			if log != nil {
				log.WithError(err).WithField("node_id", nodeID).Warn("Failed to complete node update warmup")
			}
			return
		} else if ok {
			return
		} else if log != nil {
			log.WithFields(logging.Fields{
				"node_id": nodeID,
				"reason":  reason,
			}).Debug("Node update warmup probe not ready")
		}
		if time.Now().After(deadline) {
			if !updateWarmups.isCurrent(nodeID, attempt) {
				continue
			}
			fail("warmup probe timed out", "Failed to persist node update warmup timeout")
			if log != nil {
				log.WithField("node_id", nodeID).Warn("Node update warmup probe timed out")
			}
			return
		}
		<-ticker.C
	}
}

func fenceNodeAfterUpdateWarmupFailure(nodeID string, log logging.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := FenceNodeAfterUpdateFailure(ctx, nodeID, log); err != nil && log != nil {
		log.WithError(err).WithField("node_id", nodeID).Warn("Failed to fence node after update warmup failure")
	}
}

// FenceNodeAfterUpdateFailure takes a node whose update failed out of routing
// by putting it in maintenance. When no other node of its cluster is routable,
// fencing it would take the whole cluster offline, so the node stays in (or
// returns to) normal mode and only the failed phase records the failure. A nil
// log falls back to the control registry's logger.
func FenceNodeAfterUpdateFailure(ctx context.Context, nodeID string, log logging.Logger) error {
	if !NodeIsClusterLastRoutable(nodeID) {
		return applyUpdateNodeMode(ctx, nodeID, state.NodeModeMaintenance)
	}
	if log == nil && registry != nil {
		log = registry.log
	}
	if log != nil {
		log.WithField("node_id", nodeID).Warn("Kept the cluster's last routable node in normal mode after a failed update")
	}
	node := state.DefaultManager().GetNodeState(nodeID)
	if node == nil || node.OperationalMode == "" || node.OperationalMode == state.NodeModeNormal || node.OperationalModeSetBy != UpdateOrchestratorModeSetter {
		return nil
	}
	return applyUpdateNodeMode(ctx, nodeID, state.NodeModeNormal)
}

// NodeIsClusterLastRoutable reports whether no other node of nodeID's cluster
// is healthy, fresh and in normal mode.
func NodeIsClusterLastRoutable(nodeID string) bool {
	node := state.DefaultManager().GetNodeState(nodeID)
	if node == nil {
		return false
	}
	_, nodes := state.DefaultManager().GetClusterSnapshot()
	for _, other := range nodes {
		if other == nil || other.NodeID == nodeID || other.ClusterID != node.ClusterID {
			continue
		}
		if other.IsHealthy && !other.IsStale && (other.OperationalMode == "" || other.OperationalMode == state.NodeModeNormal) {
			return false
		}
	}
	return true
}

// CompleteUpdateWarmupIfReady completes warmup once health, version reporting,
// and the warmup endpoint all confirm the applied release.
func CompleteUpdateWarmupIfReady(ctx context.Context, nodeID, targetRelease string, expectedVersions map[string]string, notBefore time.Time, log logging.Logger) (bool, string, error) {
	current, found, err := currentNodeUpdateState(nodeID)
	if err != nil {
		return false, "", err
	}
	if !found {
		return false, "update state missing", nil
	}
	if current.TargetRelease != "" && targetRelease != "" && current.TargetRelease != targetRelease {
		return false, "target release changed", nil
	}
	if !warmupCanComplete(current, expectedVersions) {
		return false, "update state changed", nil
	}
	if ok, reason := nodeWarmupReady(nodeID, current.AttemptID, targetRelease, expectedVersions, notBefore); !ok {
		return false, reason, nil
	}
	if version, mist := expectedVersions["mist"]; mist {
		ok, reason, proofErr := mistPackageProofPasses(nodeID, current.AttemptID, version)
		if proofErr != nil {
			return false, "", proofErr
		}
		if !ok {
			RequestMistPackageProof(nodeID, current.AttemptID, notBefore)
			return false, reason, nil
		}
	}
	// A node warmed up on the target release no longer needs a fence the
	// update flow placed after an earlier failed attempt.
	if updatePhaseRestoresRouting(current.Phase) || NodeFencedByUpdateOrchestrator(nodeID) {
		setCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err = applyUpdateNodeMode(setCtx, nodeID, state.NodeModeNormal); err != nil {
			return false, "", err
		}
	}
	saveCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	saved, err := SaveNodeUpdateStateIfUnchanged(saveCtx, nodeID, current.saved(), SavedNodeUpdate{TargetRelease: targetRelease, Phase: "idle"})
	if err != nil {
		return false, "", err
	}
	if !saved {
		return false, "update state changed", nil
	}
	if log != nil {
		log.WithFields(logging.Fields{
			"node_id":        nodeID,
			"target_release": targetRelease,
		}).Info("Completed node update warmup")
	}
	return true, "", nil
}

// warmupCanComplete reports whether current is still the warm-up of an update
// that applied expected, or the failure that ended it. A warm-up saves the
// components of its result, so another set means another update. A state
// without components was saved by an older Foghorn.
func warmupCanComplete(current nodeUpdateProgress, expected map[string]string) bool {
	switch current.Phase {
	case "warming", "warming_restore", "failed":
	default:
		return false
	}
	return len(current.ExpectedComponents) == 0 || maps.Equal(current.ExpectedComponents, expected)
}

func (p nodeUpdateProgress) saved() SavedNodeUpdate {
	return SavedNodeUpdate{
		TargetRelease: p.TargetRelease, Phase: p.Phase, Deadline: p.Deadline,
		UpdatedAt: p.UpdatedAt, ExpectedComponents: p.ExpectedComponents,
		RowVersion: sql.NullInt64{Int64: p.RowVersion, Valid: true},
	}
}

func nodeWarmupReady(nodeID, attemptID, targetRelease string, expectedVersions map[string]string, notBefore time.Time) (bool, string) {
	node := state.DefaultManager().GetNodeState(nodeID)
	if node == nil {
		return false, "node state missing"
	}
	if !node.IsHealthy || node.IsStale {
		return false, "node health not fresh"
	}
	if !node.LastHeartbeat.After(notBefore) && !node.LastUpdate.After(notBefore) {
		return false, "fresh heartbeat pending"
	}
	if ok, reason := expectedComponentVersionsReported(nodeID, expectedVersions); !ok {
		return false, reason
	}
	if err := probeWarmupEndpoint(nodeID, node.BaseURL); err != nil {
		return warmupProbeFailed(node, attemptID, targetRelease, notBefore, err)
	}
	return true, ""
}

func expectedComponentVersionsReported(nodeID string, expected map[string]string) (bool, string) {
	if len(expected) == 0 {
		return false, "component version confirmation missing"
	}
	if db == nil {
		return false, "component version database unavailable"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for component, version := range expected {
		if strings.TrimSpace(version) == "" {
			return false, fmt.Sprintf("%s result version missing", component)
		}
		current, err := foghorndb.New(db).GetNodeComponentVersion(ctx, foghorndb.GetNodeComponentVersionParams{NodeID: nodeID, Component: component})
		if errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Sprintf("%s version not reported", component)
		}
		if err != nil {
			return false, fmt.Sprintf("read %s version: %v", component, err)
		}
		if strings.TrimSpace(current) != version {
			return false, fmt.Sprintf("%s version %q pending", component, version)
		}
	}
	return true, ""
}

// LogNodeUpdatePhase records a persisted update phase in the Foghorn log, so a
// rollout's progress and failures are visible without reading the database.
func LogNodeUpdatePhase(nodeID, targetRelease, phase, lastError string, deadline time.Time) {
	if registry == nil || registry.log == nil {
		return
	}
	fields := logging.Fields{
		"node_id":        nodeID,
		"target_release": targetRelease,
		"phase":          phase,
	}
	if lastError != "" {
		fields["last_error"] = lastError
	}
	if !deadline.IsZero() {
		fields["phase_deadline"] = deadline.UTC().Format(time.RFC3339)
	}
	registry.log.WithFields(fields).Info("Node update phase recorded")
}

type nodeUpdateProgress struct {
	TargetRelease       string
	Phase               string
	Deadline            time.Time
	UpdatedAt           time.Time
	ExpectedComponents  map[string]string
	AttemptID           string
	AttemptIncludesMist sql.NullBool
	ClusterID           string
	RowVersion          int64
}

// SavedNodeUpdate is the saved state of a node's update. As the state to
// replace, it leaves out a zero Deadline or UpdatedAt and an invalid
// RowVersion from the comparison. As the new state, it keeps the saved
// deadline and components that it lacks, and the saved attempt unless it has
// one.
type SavedNodeUpdate struct {
	TargetRelease, Phase, LastError string
	Deadline, UpdatedAt             time.Time
	ExpectedComponents              map[string]string
	RowVersion                      sql.NullInt64
	// Attempt is what a start saves: the update it sends.
	Attempt *UpdateAttempt
}

// UpdateAttempt is one update sent to a node. ID goes out as the update's
// request_id and is empty for an update sent without one. IncludesMist is
// invalid only to put back an attempt a replica below update feature level 1
// saved. MistPackage, when set, is recorded with MistVersion in
// node_mist_sends in the transaction that saves the start.
type UpdateAttempt struct {
	ID           string
	IncludesMist sql.NullBool
	ClusterID    string
	MistPackage  string
	MistVersion  string
}

// SaveNodeUpdateStateIfUnchanged replaces a node's update state, and returns
// false if it is not the given one any more. A node without a state has no
// phase. After an error, the save can still have happened. Deadlines are kept
// to the microsecond, as the database keeps them, so a state this saved can be
// given back as prev.
func SaveNodeUpdateStateIfUnchanged(ctx context.Context, nodeID string, prev, next SavedNodeUpdate) (bool, error) {
	if db == nil {
		return true, nil
	}
	prev.Deadline, next.Deadline = prev.Deadline.Truncate(time.Microsecond), next.Deadline.Truncate(time.Microsecond)
	nextExpected, err := encodeExpectedComponents(next.ExpectedComponents)
	if err != nil {
		return false, err
	}
	prevExpected, err := encodeExpectedComponents(prev.ExpectedComponents)
	if err != nil {
		return false, err
	}
	attempt := UpdateAttempt{}
	if next.Attempt != nil {
		attempt = *next.Attempt
	}
	save := func(q *foghorndb.Queries) (int64, error) {
		switch {
		case prev.Phase == "":
			return q.InsertNodeUpdateProgressIfMissing(ctx, foghorndb.InsertNodeUpdateProgressIfMissingParams{
				NodeID: nodeID, TargetRelease: next.TargetRelease, Phase: next.Phase, LastError: next.LastError,
				Deadline: nullTime(next.Deadline), ExpectedComponents: nextExpected,
				AttemptID: attempt.ID, AttemptIncludesMist: attempt.IncludesMist, ClusterID: attempt.ClusterID,
			})
		case next.Attempt != nil:
			return q.StartNodeUpdateAttemptIfUnchanged(ctx, foghorndb.StartNodeUpdateAttemptIfUnchangedParams{
				NodeID: nodeID, TargetRelease: next.TargetRelease, Phase: next.Phase, LastError: next.LastError,
				Deadline: nullTime(next.Deadline), ExpectedComponents: nextExpected,
				AttemptID: attempt.ID, AttemptIncludesMist: attempt.IncludesMist, ClusterID: attempt.ClusterID,
				PrevTargetRelease: prev.TargetRelease, PrevPhase: prev.Phase, PrevExpectedComponents: cmp.Or(prevExpected.String, "{}"),
				PrevUpdatedAt: nullTime(prev.UpdatedAt), PrevDeadline: nullTime(prev.Deadline), PrevRowVersion: prev.RowVersion,
			})
		default:
			return q.UpdateNodeUpdateProgressIfUnchanged(ctx, foghorndb.UpdateNodeUpdateProgressIfUnchangedParams{
				NodeID: nodeID, TargetRelease: next.TargetRelease, Phase: next.Phase, LastError: next.LastError,
				Deadline: nullTime(next.Deadline), ExpectedComponents: nextExpected,
				PrevTargetRelease: prev.TargetRelease, PrevPhase: prev.Phase, PrevExpectedComponents: cmp.Or(prevExpected.String, "{}"),
				PrevUpdatedAt: nullTime(prev.UpdatedAt), PrevDeadline: nullTime(prev.Deadline), PrevRowVersion: prev.RowVersion,
			})
		}
	}
	var rows int64
	if attempt.MistPackage == "" {
		rows, err = save(foghorndb.New(db))
	} else {
		// The package is recorded only with a saved start, and never sent without
		// its record.
		err = database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
			q := foghorndb.New(tx)
			saved, saveErr := save(q)
			if saveErr != nil || saved == 0 {
				rows = saved
				return saveErr
			}
			if sendErr := q.RecordNodeMistSend(ctx, foghorndb.RecordNodeMistSendParams{
				NodeID: nodeID, Package: attempt.MistPackage, MistVersion: attempt.MistVersion,
				TargetRelease: next.TargetRelease, AttemptID: attempt.ID,
			}); sendErr != nil {
				return sendErr
			}
			rows = saved
			return nil
		})
	}
	if err != nil || rows == 0 {
		return false, err
	}
	LogNodeUpdatePhase(nodeID, next.TargetRelease, next.Phase, next.LastError, next.Deadline)
	return true, nil
}

func nullTime(at time.Time) sql.NullTime {
	return sql.NullTime{Time: at, Valid: !at.IsZero()}
}

func encodeExpectedComponents(components map[string]string) (sql.NullString, error) {
	if len(components) == 0 {
		return sql.NullString{}, nil
	}
	encoded, err := json.Marshal(components)
	return sql.NullString{String: string(encoded), Valid: err == nil}, err
}

var errUpdateStateChanged = errors.New("update state changed while its result was handled")

// saveUpdateResult saves what a result means for the update that was read. An
// error makes Helmsman deliver the result again, to be decided on what is saved
// then. When a save fails, it can still have happened: reading the state back
// shows a saved warmup, which has to be followed up.
func saveUpdateResult(nodeID string, prev nodeUpdateProgress, next SavedNodeUpdate) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	next.Deadline = next.Deadline.Truncate(time.Microsecond)
	saved, err := SaveNodeUpdateStateIfUnchanged(ctx, nodeID, SavedNodeUpdate{
		TargetRelease: prev.TargetRelease, Phase: prev.Phase, UpdatedAt: prev.UpdatedAt, ExpectedComponents: prev.ExpectedComponents,
		RowVersion: sql.NullInt64{Int64: prev.RowVersion, Valid: true},
	}, next)
	if saved {
		return nil
	}
	if err == nil {
		return errUpdateStateChanged
	}
	current, found, readErr := currentNodeUpdateState(nodeID)
	if readErr == nil && found && !next.Deadline.IsZero() && current.Deadline.Equal(next.Deadline) &&
		current.Phase == next.Phase && current.TargetRelease == next.TargetRelease && maps.Equal(current.ExpectedComponents, next.ExpectedComponents) {
		return nil
	}
	return err
}

// resultIsForComponents reports whether a result lists exactly the components
// that were sent. A result of an earlier update of the same release, such as
// Helmsman's, can arrive again at any time and on any replica. An update that
// was started by a Foghorn that did not save its components matches any result.
func resultIsForComponents(result *ipcpb.UpdateApplyResult, sent map[string]string) bool {
	if len(sent) == 0 {
		return true
	}
	seen := make(map[string]bool, len(sent))
	for _, component := range result.GetComponents() {
		if component == nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(component.GetComponent()))
		if _, ok := sent[name]; !ok || seen[name] {
			return false
		}
		seen[name] = true
	}
	return len(seen) == len(sent)
}

func currentNodeUpdateState(nodeID string) (nodeUpdateProgress, bool, error) {
	if db == nil || strings.TrimSpace(nodeID) == "" {
		return nodeUpdateProgress{}, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	row, err := foghorndb.New(db).GetNodeUpdateProgress(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nodeUpdateProgress{}, false, nil
	}
	if err != nil {
		return nodeUpdateProgress{}, false, err
	}
	progress := nodeUpdateProgress{
		TargetRelease: row.TargetRelease, Phase: row.Phase, UpdatedAt: row.UpdatedAt,
		AttemptID: row.AttemptID, AttemptIncludesMist: row.AttemptIncludesMist, ClusterID: row.ClusterID, RowVersion: row.RowVersion,
	}
	if row.Deadline.Valid {
		progress.Deadline = row.Deadline.Time
	}
	if row.ExpectedComponents != "" {
		if err := json.Unmarshal([]byte(row.ExpectedComponents), &progress.ExpectedComponents); err != nil {
			return nodeUpdateProgress{}, false, fmt.Errorf("parse expected components for %s: %w", nodeID, err)
		}
	}
	return progress, true, nil
}

func updatePhaseRestoresRouting(phase string) bool {
	switch phase {
	case "cordoning", "draining", "drained", "updating_restore", "warming_restore":
		return true
	default:
		return false
	}
}

func updatePhaseNeedsMistWarmup(phase string) bool {
	switch phase {
	case "cordoning", "draining", "drained", "updating", "updating_restore", "warming", "warming_restore":
		return true
	default:
		return false
	}
}

// updatePhaseAcceptsApplyResult reports whether an update still waits for its
// result. A warmup starts by saving that result, so another one is a repeat.
func updatePhaseAcceptsApplyResult(phase string) bool {
	switch phase {
	case "updating", "updating_restore":
		return true
	default:
		return false
	}
}

// S3ClientInterface defines the storage operations used by freeze, sync,
// cleanup, and DVR chapter materialization.
type S3ClientInterface interface {
	GeneratePresignedPUT(key string, expiry time.Duration) (string, error)
	GeneratePresignedGET(key string, expiry time.Duration) (string, error)
	PutObject(ctx context.Context, key string, body []byte, contentType string) error
	ListPrefix(ctx context.Context, prefix string) ([]string, error)
	Delete(ctx context.Context, key string) error
	DeleteByURL(ctx context.Context, s3URL string) error
	DeletePrefix(ctx context.Context, prefix string) (int, error)
	ParseS3URL(s3URL string) (string, error)
	// ParseLocalS3URL is ParseS3URL with a bucket guard: it errors unless the URL is under THIS cell's local
	// bucket, so a foreign/remote-provider pointer is never presigned or routed as a local object.
	ParseLocalS3URL(s3URL string) (string, error)
	BuildClipS3Key(tenantID, streamName, clipHash, format string) string
	BuildDVRS3Key(tenantID, internalName, dvrHash string) string
	BuildVodS3Key(tenantID, artifactHash, filename string) string
	BuildS3URL(key string) string
	// Exists / GetObjectSize HEAD the object so completion can VERIFY a node's self-reported upload before
	// promoting it to durable state (both satisfied by *storage.S3Client). Exists maps not-found to (false, nil);
	// a transient error is returned so the caller can leave the attempt retryable rather than fail it.
	Exists(ctx context.Context, key string) (bool, error)
	GetObjectSize(ctx context.Context, key string) (int64, error)
	// HeadObjectInfo returns existence + size + ETag in one HEAD; PromoteObject copies a staging object to
	// the canonical key conditional on that ETag and returns the copy's ETag ("" when the provider omits it).
	// Together they let completion consume an attempt-scoped staging upload without ever exposing a
	// canonical-key PUT to the node.
	HeadObjectInfo(ctx context.Context, key string) (bool, int64, string, error)
	PromoteObject(ctx context.Context, srcKey, dstKey, ifMatchETag string) (string, error)
	// The multipart calls publish a media object that is too large for one PUT and one copy.
	CreateMultipartUpload(ctx context.Context, key, contentType string) (string, error)
	GeneratePresignedUploadParts(key, uploadID string, partCount int, expiry time.Duration) ([]storage.UploadPart, error)
	ListUploadedParts(ctx context.Context, key, uploadID string) ([]storage.UploadedPart, error)
	CompleteMultipartUpload(ctx context.Context, key, uploadID string, parts []storage.CompletedPart) error
	AbortMultipartUpload(ctx context.Context, key, uploadID string) error
	// BackendDescriptor returns this client's IMMUTABLE storage-backend identity (bucket, endpoint, region, prefix),
	// so a write can capture the backend_id fingerprint (BackendFingerprint) it landed on for repoint-safe cleanup later.
	BackendDescriptor() (bucket, endpoint, region, prefix string)
}

var s3Client S3ClientInterface

// SetS3Client sets the S3 client for cold storage operations.
func SetS3Client(client S3ClientInterface) {
	s3Client = client
}

// Storage delegation wiring. Set once at startup from cmd/foghorn/main.go;
// nil-safe defaults fall back to "always local mint" for tests and for
// deployments running without federation enabled.
var (
	storageResolverFactory func(ctx context.Context, tenantID string) *storage.ClusterResolver
	storageDeleteDelegate  StorageDeleteDelegate
)

// StorageDeleteDelegate sends a DeleteStorageObjects request to the
// Foghorn pool that owns the named storage cluster's S3. Wired from
// main.go to the federation client + peer manager pair; absent in tests
// or when federation isn't enabled. Cleanup paths fall back to a clear
// "remote storage cleanup pending" when the delegate is nil so we don't
// accidentally delete against the wrong bucket.
type StorageDeleteDelegate func(ctx context.Context, targetClusterID string, req *foghornfederationpb.DeleteStorageObjectsRequest) (*foghornfederationpb.DeleteStorageObjectsResponse, error)

// SetStorageResolverFactory wires the per-request storage cluster resolver
// factory. Called once at startup.
func SetStorageResolverFactory(f func(ctx context.Context, tenantID string) *storage.ClusterResolver) {
	storageResolverFactory = f
}

// SetStorageDeleteDelegate wires the cross-cluster DeleteStorageObjects
// sender used by cleanup paths when an artifact's storage_cluster_id
// points to a peer cluster. Called once at startup.
func SetStorageDeleteDelegate(d StorageDeleteDelegate) {
	storageDeleteDelegate = d
}

// GetStorageDeleteDelegate returns the wired delegate (nil when
// federation isn't enabled). Cleanup helpers consume it via this
// accessor to keep the package boundary thin and testable.
func GetStorageDeleteDelegate() StorageDeleteDelegate {
	return storageDeleteDelegate
}

// mintAttemptID mints a server-owned freeze attempt id (128 bits of entropy, hex). The node ECHOES it at
// completion, so the DB claim binds a Foghorn-ASSIGNED operation rather than a node-chosen request id.
// Returns "" on a crypto/rand failure so the caller FAILS CLOSED (never reusing a predictable id across
// attempts, which would let a retry consume another attempt's staging capability).
func mintAttemptID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(b[:])
}

// FreezeStagingKey derives the attempt-scoped staging object key from the base descriptor key. The presigned
// PUT (both the interactive permission path and the reconciler push path) targets this key; completion HEAD-
// verifies it and promotes it to a FRESH attempt-versioned CANDIDATE key (FreezePublishKey) — never the bare
// descriptor key. Scoping by the attempt id makes staging keys unguessable across attempts. It is the ONE
// staging-key builder both freeze dispatch paths and completion share.
func FreezeStagingKey(canonicalKey, attemptID string) string {
	return canonicalKey + ".staging." + attemptID
}

// FreezePublishKey derives the IMMUTABLE, attempt-versioned CANDIDATE key that a completion PUBLISHES the media
// object to — the durable address recorded in active_object_key once the guarded CAS flips the pointer to it.
// It is distinct from both the staging key (which the node holds a PUT for) and the bare descriptor key:
// publishing to a fresh per-attempt key means a promote never overwrites an already-served object, so a
// rollback after the copy cannot expose uncommitted bytes. The .dtsh index is NOT co-located here — it is
// version-addressed independently at FreezePublishDtshKey (<k>.dtsh.att-<attempt>).
func FreezePublishKey(canonicalKey, attemptID string) string {
	return canonicalKey + ".att-" + attemptID
}

// FreezePublishDtshKey derives the IMMUTABLE, attempt-versioned key the .dtsh index is PUBLISHED to (recorded
// in active_dtsh_key). Flat and derivable from (canonical, attempt) exactly like the staging key, so recovery
// and the terminal-clear trigger can reconstruct it. Version-addressing the .dtsh (not co-locating it at a
// fixed <media>.dtsh) means a late/duplicate attempt writes a DIFFERENT key and can never overwrite the live
// index before losing its CAS — the same guarantee the main object has.
func FreezePublishDtshKey(canonicalKey, attemptID string) string {
	return canonicalKey + ".dtsh.att-" + attemptID
}

// FreezeAssignment is the server-owned outcome of authorizing + claiming a LOCAL freeze.
type FreezeAssignment struct {
	AttemptID    string // server-minted; the node echoes it at completion
	CanonicalKey string // base descriptor key (persisted as sync_object_key); completion derives the staging + versioned candidate keys from it, never handing it to the node
	// DtshStagingURL is the presigned PUT to the attempt's .dtsh index staging key. The node uploads the index
	// with the media, so one completion publishes both and the artifact is never synced without its index.
	DtshStagingURL string
	Multipart      *ipcpb.MultipartFreeze // the media upload, straight to the attempt's candidate object
	DestCluster    string                 // the artifact's origin cluster, whose storage this cell mints into
}

// PrepareLocalFreezeAssignment is the SINGLE shared freeze contract used by BOTH the interactive permission
// path and the proactive reconciler push path, so neither can store to the wrong backend or skip
// authorization. The durable destination is the artifact's ORIGIN cluster: the uploading node must belong to
// that cluster, and the origin's backing must be THIS cell's local backend. It then server-mints the attempt,
// presigns the attempt-scoped STAGING PUT, and CLAIMS the attempt (persisting the canonical key). Returns a
// structured denial reason when ok=false; the artifact is left untouched on any denial.
func PrepareLocalFreezeAssignment(ctx context.Context, assetType, assetHash, tenantID, streamName, serverFormat, originClusterID, nodeID string, expiry time.Duration) (FreezeAssignment, string, bool) {
	destCluster := strings.TrimSpace(originClusterID)
	if destCluster == "" {
		return FreezeAssignment{}, "origin_cluster_unknown", false
	}

	nodeCluster := ""
	if ns := state.DefaultManager().GetNodeState(nodeID); ns != nil {
		nodeCluster = ns.ClusterID
	}
	if !authorizeStorageReplication(nodeCluster, destCluster) {
		return FreezeAssignment{}, "cluster_not_authorized", false
	}
	if s3Client == nil {
		return FreezeAssignment{}, "s3_not_configured", false
	}
	if !canMintOriginLocallyFn(ctx, tenantID, destCluster) {
		return FreezeAssignment{}, "origin_storage_remote", false
	}

	attemptID := mintAttemptID()
	if attemptID == "" {
		return FreezeAssignment{}, "attempt_mint_failed", false
	}

	canonicalKey := ""
	switch assetType {
	case "clip":
		canonicalKey = s3Client.BuildClipS3Key(tenantID, streamName, assetHash, serverFormat)
	case "vod":
		canonicalKey = s3Client.BuildVodS3Key(tenantID, assetHash, fmt.Sprintf("%s.%s", assetHash, serverFormat))
	}
	if canonicalKey == "" {
		return FreezeAssignment{}, "unsupported_asset_type", false
	}
	size, err := freezeSourceSizeFn(ctx, assetHash, nodeID, tenantID)
	if err != nil {
		return FreezeAssignment{}, "source_size_unavailable", false
	}
	if _, _, ok := storage.PlanServerMultipart(size); !ok {
		return FreezeAssignment{}, "unsupported_size", false // empty or not reported yet, or above the largest object
	}
	if supported, known := NodeFreezeProtocolOK(nodeID); known && !supported {
		return FreezeAssignment{}, "sidecar_protocol_unsupported", false
	}
	dtshStagingURL, err := s3Client.GeneratePresignedPUT(FreezeStagingKey(canonicalKey+".dtsh", attemptID), expiry)
	if err != nil {
		return FreezeAssignment{}, "presign_failed", false
	}

	// storage_cluster_id stays NULL: NULL means "same as origin_cluster_id", which is always the case here.
	claimed, cErr := claimFreezeAttempt(ctx, assetHash, attemptID, nodeID, tenantID, "", canonicalKey)
	if cErr != nil {
		// A failed claim call does not prove the claim did not commit: a COMMIT the server applies after the
		// client gave up leaves the row in_progress under an attempt no node will ever upload, which only stale
		// recovery would reap. Release it so the failed-freeze retry re-drives the artifact.
		releaseUndeliveredFreezeClaim(assetHash, attemptID, nodeID, tenantID)
		return FreezeAssignment{}, "claim_failed", false
	}
	if !claimed {
		return FreezeAssignment{}, "not_claimable", false
	}
	multipart, err := beginMultipartFreeze(ctx, tenantID, attemptID, canonicalKey, serverFormat, size)
	if err != nil {
		controlLogger().WithError(err).WithFields(logging.Fields{"asset_hash": assetHash, "attempt_id": attemptID, "size_bytes": size}).
			Warn("Could not begin a multipart freeze")
		releaseUndeliveredFreezeClaim(assetHash, attemptID, nodeID, tenantID)
		return FreezeAssignment{}, "multipart_begin_failed", false
	}
	return FreezeAssignment{AttemptID: attemptID, CanonicalKey: canonicalKey, Multipart: multipart, DtshStagingURL: dtshStagingURL, DestCluster: destCluster}, "", true
}

// resolveThumbnailStorageCluster resolves the durable destination for an artifact thumbnail: the artifact's
// ORIGIN cluster. A missing resolver or an unknown origin FAILS CLOSED (StorageUnavailable); there is no
// fallback to this cell or to any tenant-level cluster. An origin served by another Foghorn resolves to
// federation, which the upload flow mints through that Foghorn.
func resolveThumbnailStorageCluster(ctx context.Context, tenantID, originClusterID string) (string, storage.StorageMintMode) {
	if storageResolverFactory == nil {
		return "", storage.StorageUnavailable
	}
	resolver := storageResolverFactory(ctx, tenantID)
	if resolver == nil {
		return "", storage.StorageUnavailable
	}
	return resolver.ResolveOriginDurable(originClusterID)
}

// freezePermissionTimeout bounds one FreezePermission exchange. The sidecar waits 30 s for the reply, so the
// metadata reads and the claim transaction can ride out a multi-second database write stall and still answer.
const freezePermissionTimeout = 20 * time.Second

// freezeClaimReleaseTimeout bounds the release of a claim whose outcome the claim call could not report.
const freezeClaimReleaseTimeout = 10 * time.Second

// processFreezePermissionRequest handles freeze permission requests from Helmsman
// Generates presigned URLs for secure S3 uploads without exposing credentials
func processFreezePermissionRequest(req *ipcpb.FreezePermissionRequest, nodeID string, connProtocolVersion int32, connFence int64, stream ipcpb.HelmsmanControl_ConnectServer, logger logging.Logger) {
	requestID := req.GetRequestId()
	assetType := req.GetAssetType()
	assetHash := req.GetAssetHash()
	sizeBytes := req.GetSizeBytes()

	logger.WithFields(logging.Fields{
		"request_id": requestID,
		"asset_type": assetType,
		"asset_hash": assetHash,
		"size_bytes": sizeBytes,
		"node_id":    nodeID,
	}).Info("Processing freeze permission request")

	// Note: the s3Client nil-check is deferred until after the storage resolver runs, so the resolver
	// verdict (unavailable / peer-cluster reject / local) is produced first with a structured reason
	// rather than a blanket "s3_not_configured".

	ctx, cancel := context.WithTimeout(context.Background(), freezePermissionTimeout)
	defer cancel()

	if assetType == "dvr" || assetType == "dvr_segment" || assetType == "dvr_manifest" {
		sendFreezePermissionResponse(stream, &ipcpb.FreezePermissionResponse{
			RequestId: requestID,
			AssetHash: assetHash,
			Approved:  false,
			Reason:    "dvr_freeze_unsupported",
		}, logger)
		return
	}

	// Server-observed protocol gate: a sidecar that predates the staged, server-minted freeze protocol would
	// upload to the canonical key and complete without the attempt id, so a granted freeze could never verify
	// or match the completion CAS. Deny explicitly (fail closed) so an un-upgraded node is signalled rather
	// than silently accumulating in_progress attempts that only stale recovery reaps. The version is the one
	// CAPTURED for THIS session at Register (passed in), so the check and the response below are bound to the
	// same connection that made the request — a concurrent reconnect cannot admit this request under a
	// different session's version.
	if !ControlFeaturesForProtocol(connProtocolVersion).MultipartFreeze {
		logger.WithFields(logging.Fields{"node_id": nodeID, "protocol_version": connProtocolVersion, "required": MultipartFreezeProtocolMin}).
			Warn("Denying freeze: sidecar control-protocol version predates staged freeze; upgrade the sidecar")
		sendFreezePermissionResponse(stream, &ipcpb.FreezePermissionResponse{
			RequestId: requestID,
			AssetHash: assetHash,
			Approved:  false,
			Reason:    "sidecar_protocol_unsupported",
		}, logger)
		return
	}

	lookupHash := assetHash
	lookupType := assetType

	// Resolve tenant (and stream/origin) via the identity facade FIRST — the foghorn.artifacts lookup
	// below MUST be tenant-scoped so a request can never read another tenant's row (partition scoping /
	// authorization, not collision avoidance: artifact_hash is a randomly-minted, globally-unique id).
	// origin_cluster_id is used only for storage-cluster attribution (scAttr), not destination selection.
	var tenantID, commodoreOrigin, commodoreStream string
	var identityErr error
	if resolver := identity.Default(); resolver != nil {
		resolveCtx, resolveCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer resolveCancel()
		if id, resolveErr := resolver.ResolveArtifact(resolveCtx, assetHash, assetType); resolveErr == nil {
			tenantID = id.TenantID
			commodoreStream = id.StreamInternalName
			commodoreOrigin = id.OriginClusterID
		} else {
			identityErr = resolveErr
		}
	} else {
		identityErr = errors.New("identity resolver not configured")
	}

	// TENANT-SCOPED metadata lookup (stream/origin/sync_status/format). The catalog format is the
	// IMMUTABLE server-owned input to the canonical S3 key, so this read must FAIL CLOSED: a transient DB
	// error would otherwise default the format to mp4 and mint an mp4 key, while completion (which
	// re-reads the row) could later record a *.webm key synced. On a genuine query error we reject the
	// freeze; only sql.ErrNoRows (row not yet registered) is tolerated — the authorization gate below
	// then rejects it anyway.
	var streamName string
	var originCluster sql.NullString
	var storageClusterCol sql.NullString
	var syncStatus sql.NullString
	var catalogFormat string
	if tenantID != "" {
		meta, metaErr := foghorndb.New(db).GetFreezeArtifactMetadata(ctx, foghorndb.GetFreezeArtifactMetadataParams{
			ArtifactHash: lookupHash, ArtifactType: lookupType, TenantID: tenantID,
		})
		if metaErr == nil {
			streamName, originCluster, storageClusterCol, syncStatus = meta.StreamInternalName.String, meta.OriginClusterID, meta.StorageClusterID, meta.SyncStatus
			catalogFormat = meta.Format
		} else if !errors.Is(metaErr, sql.ErrNoRows) {
			logger.WithError(metaErr).WithField("asset_hash", lookupHash).Warn("Freeze metadata lookup failed; rejecting (cannot derive canonical object key without the catalog format)")
			sendFreezePermissionResponse(stream, &ipcpb.FreezePermissionResponse{
				RequestId: requestID, AssetHash: assetHash, Approved: false, Reason: "metadata_unavailable",
			}, logger)
			return
		}
	}
	// The canonical key's format is server-owned (catalog), defaulting to mp4 when the catalog has none
	// yet — the SAME default completion applies, so the two stages always agree on the object.
	serverFormat := "mp4"
	if f := strings.TrimSpace(catalogFormat); f != "" {
		serverFormat = f
	}
	if streamName == "" {
		streamName = commodoreStream
	}
	if commodoreOrigin != "" && !originCluster.Valid {
		originCluster = sql.NullString{String: commodoreOrigin, Valid: true}
	}

	// AUTHORIZATION — enforced BEFORE any state creation (no lifecycle row is written for an
	// unauthorized request), in TWO independent gates:
	//
	//   (1) POSSESSION (here): the requesting node must hold a COMPLETE, non-orphaned copy of a LIVE
	//       (non-deleted) artifact (foghorn.artifact_nodes, tenant-scoped via the artifacts join). Same
	//       canonical "servable complete copy" predicate the relay/reconciler use.
	//
	//   (2) TWO-SIDED STORAGE AUTHORITY (after the destination is resolved, below): possession is
	//       SELF-ATTESTED, so it is necessary but not sufficient. The node's SERVER-OWNED tenant/cluster
	//       (Quartermaster enrollment, held in NodeState) must be authorized to replicate for the artifact
	//       tenant, AND the tenant must be entitled to the destination cluster Foghorn resolves — the same
	//       tenant_cluster_access entitlement the cross-cluster serving path uses. See authorizeStorageReplication.
	//
	// Fail closed on a DB error, no qualifying copy, or an unauthorized cluster/tenant. (Completion later
	// re-checks request/node/state and consumes the persisted server-derived descriptor.)
	if tenantID == "" {
		reason := "identity_invalid"
		if errors.Is(identityErr, identity.ErrUnavailable) {
			reason = "identity_unavailable"
		} else if errors.Is(identityErr, identity.ErrUnknown) || errors.Is(identityErr, identity.ErrNotFound) {
			reason = "asset_not_found"
		} else if identityErr != nil {
			reason = "identity_unavailable"
		}
		entry := logger.WithFields(logging.Fields{"asset_hash": assetHash, "asset_type": assetType, "reason": reason})
		if reason == "asset_not_found" {
			entry.Debug("Freeze skipped for uncatalogued asset")
		} else {
			entry.WithError(identityErr).Warn("Could not resolve tenant for freeze request")
		}
		sendFreezePermissionResponse(stream, &ipcpb.FreezePermissionResponse{
			RequestId: requestID, AssetHash: assetHash, Approved: false, Reason: reason,
		}, logger)
		return
	}
	nodeHoldsCopy, aErr := foghorndb.New(db).NodeHoldsLiveArtifactCopy(ctx, foghorndb.NodeHoldsLiveArtifactCopyParams{
		ArtifactHash: lookupHash, NodeID: nodeID, TenantID: tenantID,
	})
	if aErr != nil {
		logger.WithError(aErr).WithFields(logging.Fields{"asset_hash": lookupHash, "node_id": nodeID}).
			Error("Failed to verify node artifact ownership for freeze permission")
		sendFreezePermissionResponse(stream, &ipcpb.FreezePermissionResponse{
			RequestId: requestID, AssetHash: assetHash, Approved: false, Reason: "authorization_check_failed",
		}, logger)
		return
	}
	if !nodeHoldsCopy {
		logger.WithFields(logging.Fields{"asset_hash": lookupHash, "node_id": nodeID, "tenant_id": tenantID}).
			Warn("Denying freeze permission: requesting node holds no complete, non-orphaned copy of the live artifact")
		sendFreezePermissionResponse(stream, &ipcpb.FreezePermissionResponse{
			RequestId: requestID, AssetHash: assetHash, Approved: false, Reason: "node_copy_absent",
		}, logger)
		return
	}

	// Possession (gate 1) above proved a live foghorn.artifacts row + a complete node copy exist for this
	// (tenant, hash), so there is no missing-row recovery or uncataloged-reject path here: a truly absent
	// artifact fails the ownership gate and returned above. streamName/origin come from the tenant-scoped
	// lookup or the identity facade.

	// Resolve the storage cluster for this asset using the same chain
	// CreateVodUpload uses: origin artifact row, tenant routing, then this
	// Foghorn's process cluster. The chosen
	// cluster decides local-mint vs federated-mint vs reject; it also
	// drives the storage_cluster_id we persist below for read-side
	// reconstruction.
	originClusterID := ""
	if originCluster.Valid {
		originClusterID = originCluster.String
	}

	// Already durably stored on a REMOTE cluster → skip upload, just evict the local warm copy. Checked
	// BEFORE authorizing a new mint (possession authorizes eviction of an already-durable copy). Requires
	// VERIFIED durability (sync_status='synced'); the DURABLE location is storage_cluster_id ONLY — a
	// not-yet-synced artifact has a NULL storage_cluster_id and proceeds to a local mint into its origin's storage.
	artifactStorageCluster := strings.TrimSpace(storageClusterCol.String)
	if artifactStorageCluster != "" && artifactStorageCluster != localClusterID && !isServedCluster(artifactStorageCluster) {
		if !syncStatus.Valid || syncStatus.String != "synced" {
			logger.WithFields(logging.Fields{
				"asset_hash": assetHash, "storage_cluster": artifactStorageCluster, "sync_status": syncStatus.String,
			}).Warn("Rejecting freeze: remote storage cluster but artifact is not yet durably synced (cannot verify remote durability from this cell)")
			sendFreezePermissionResponse(stream, &ipcpb.FreezePermissionResponse{
				RequestId: requestID, AssetHash: assetHash, Approved: false, Reason: "remote_not_durable",
			}, logger)
			return
		}
		logger.WithFields(logging.Fields{"asset_hash": assetHash, "storage_cluster": artifactStorageCluster}).
			Info("Remote artifact already durably synced — skip_upload=true (evict local warm copy)")
		sendFreezePermissionResponse(stream, &ipcpb.FreezePermissionResponse{
			RequestId: requestID, AssetHash: assetHash, Approved: true, SkipUpload: true,
		}, logger)
		return
	}

	// Bind admission to the CURRENT session before claiming: if this connection was superseded by a reconnect
	// between the request's arrival and this goroutine (a new fence now owns the node), do NOT claim an attempt
	// or presign — the response would go to a dead stream and the claim would be orphaned. The newer connection
	// re-drives its own freezes. (SendLocalFreezeRequest applies the same current-session discipline for the
	// proactive path.)
	if !connIsCurrentOwner(nodeID, connFence) {
		logger.WithFields(logging.Fields{"asset_hash": assetHash, "node_id": nodeID, "conn_fence": connFence}).
			Warn("Ignoring freeze permission request from a superseded connection")
		return
	}

	// STORAGE ASSIGNMENT (gate 2 + mint + claim), through the ONE shared contract the reconciler also uses:
	// the destination is the artifact's origin cluster, the node must belong to it, and the origin's backing must
	// be THIS cell's local backend; then server-mint the attempt, presign the attempt-scoped STAGING PUT, and
	// claim. Any denial leaves the artifact untouched.
	expiry := storage.LongestUploadURL
	assignment, reason, ok := PrepareLocalFreezeAssignment(ctx, assetType, assetHash, tenantID, streamName, serverFormat, originClusterID, nodeID, expiry)
	if !ok {
		logger.WithFields(logging.Fields{"asset_hash": assetHash, "node_id": nodeID, "tenant_id": tenantID, "reason": reason}).
			Warn("Freeze permission denied")
		sendFreezePermissionResponse(stream, &ipcpb.FreezePermissionResponse{
			RequestId: requestID, AssetHash: assetHash, Approved: false, Reason: reason,
		}, logger)
		return
	}

	grant := &ipcpb.FreezePermissionResponse{
		RequestId:           requestID,
		AssetHash:           assetHash,
		Approved:            true,
		PresignedDtshPutUrl: assignment.DtshStagingURL,
		UrlExpirySeconds:    int64(expiry.Seconds()),
		AttemptId:           assignment.AttemptID,
		Multipart:           assignment.Multipart,
	}
	// FENCE the GRANT to THIS connection generation: it carries a freshly CLAIMED, server-minted attempt, so if
	// a reconnect superseded this connection in the window between the admission check above and here, the grant
	// must NOT reach the retired stream — the newer connection re-drives its own freezes and stale recovery
	// reclaims the orphaned claim. Route through the conn's sendGate (same discipline as SendLocalFreezeRequest)
	// so the superseded check and Send cannot interleave with retirement; a non-current stream is skipped.
	c, ok := currentControlConn(nodeID, stream)
	if !ok {
		logger.WithFields(logging.Fields{"asset_hash": assetHash, "node_id": nodeID, "attempt_id": assignment.AttemptID}).
			Warn("Not sending freeze grant: connection is no longer the current session (superseded by a reconnect)")
		return
	}
	c.sendGate.Lock()
	if c.superseded.Load() || !connIsCurrentlyRegistered(nodeID, c) {
		c.sendGate.Unlock()
		logger.WithFields(logging.Fields{"asset_hash": assetHash, "node_id": nodeID, "attempt_id": assignment.AttemptID}).
			Warn("Not sending freeze grant: connection superseded after admission")
		return
	}
	sendFreezePermissionResponse(stream, grant, logger)
	c.sendGate.Unlock()

	logger.WithFields(logging.Fields{
		"request_id": requestID, "attempt_id": assignment.AttemptID, "asset_hash": assetHash, "asset_type": assetType,
	}).Info("Freeze permission granted with presigned URLs")
}

// sendFreezePermissionResponse sends a FreezePermissionResponse back to Helmsman
func sendFreezePermissionResponse(stream ipcpb.HelmsmanControl_ConnectServer, response *ipcpb.FreezePermissionResponse, logger logging.Logger) {
	msg := &ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_FreezePermissionResponse{FreezePermissionResponse: response},
	}

	if err := stream.Send(msg); err != nil {
		logger.WithFields(logging.Fields{
			"request_id": response.RequestId,
			"error":      err,
		}).Error("Failed to send freeze permission response")
	}
}

// releaseUndeliveredFreezeClaim reverts an attempt this cell claimed but never handed to a node to the retryable
// 'failed' state. The UPDATE is guarded by the attempt identity, so it touches nothing when the claim did not commit,
// and it waits on the row lock of a claim whose COMMIT is still in flight, so it cannot run before that claim lands.
// It runs on its own budget because the caller's context is usually the one that just expired.
func releaseUndeliveredFreezeClaim(assetHash, attemptID, nodeID, tenantID string) {
	if db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), freezeClaimReleaseTimeout)
	defer cancel()
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		_, uErr := foghorndb.New(tx).RevertFailedFreezeDispatch(ctx, foghorndb.RevertFailedFreezeDispatchParams{
			ArtifactHash: assetHash, SyncRequestID: sql.NullString{String: attemptID, Valid: true},
			SyncNodeID: sql.NullString{String: nodeID, Valid: true}, TenantID: tenantID,
		})
		return uErr
	})
	if err != nil {
		controlLogger().WithError(err).WithFields(logging.Fields{"asset_hash": assetHash, "attempt_id": attemptID, "node_id": nodeID}).
			Warn("Could not release an undelivered freeze claim; stale freeze recovery reclaims it")
	}
}

// claimFreezeAttempt is the local-mint convenience wrapper over ClaimFreezeAttempt using the package db
// handle; see ClaimFreezeAttempt for the guarded-claim contract.
func claimFreezeAttempt(ctx context.Context, assetHash, requestID, nodeID, tenantID, storageCluster, objectKey string) (claimed bool, err error) {
	return ClaimFreezeAttempt(ctx, db, assetHash, requestID, nodeID, tenantID, storageCluster, objectKey)
}

// ClaimFreezeAttempt is the one guarded freeze-claim, invoked by PrepareLocalFreezeAssignment for both the
// interactive and reconciler paths. In a single tenant-scoped UPDATE it re-authorizes (status='ready', a
// complete non-orphaned copy present on this node) and reserves the attempt, persisting the attempt
// identity (the SERVER-MINTED attempt id + authenticated node id), the resolved storage cluster, and the
// server-derived sync_object_key together. An idempotent same-attempt/node re-claim is accepted only with
// the identical key+cluster, so the persisted descriptor is immutable and completion promotes exactly the
// object the presigned PUT targeted. Returns claimed=false (deny) on a DB error or an unclaimable row.
func ClaimFreezeAttempt(ctx context.Context, dbh *sql.DB, assetHash, requestID, nodeID, tenantID, storageCluster, objectKey string) (claimed bool, err error) {
	if dbh == nil {
		return false, nil // no DB → cannot record an attempt → deny (fail closed)
	}
	if tenantID == "" || requestID == "" || nodeID == "" {
		return false, nil // identity incomplete → cannot scope the attempt → deny (fail closed)
	}
	if objectKey == "" {
		return false, nil // no server-derived descriptor → cannot bind the object → deny (fail closed)
	}
	// The winning (re)publication writes the object to THIS cell's CURRENT store, so the row MUST adopt the proven
	// current fingerprint. Require it: no local fingerprint (no S3 wired) means we cannot attribute the freeze, so deny
	// rather than fall back to a stale/empty backend the strict cleanup worker would later refuse.
	localBID := localBackendFingerprint()
	if localBID == "" {
		return false, fmt.Errorf("claim freeze attempt %s: no local backend fingerprint (no local S3 store) to attribute the freeze", requestID)
	}
	// status = 'ready' is the lifecycle-ready gate: a clip/vod is freezable ONLY after processing has
	// published it. A complete copy reported while the artifact is still 'uploading'/'processing' must NOT
	// be claimable, because the processing completion resets sync_status/storage_location (and may rewrite
	// format) and would strand a freeze claimed too early. The INITIAL claim (pending/failed/synced) binds
	// the descriptor + storage cluster. An idempotent same-request/node re-claim is accepted ONLY when it
	// carries the IDENTICAL object key AND storage cluster: a retry that computed a different key/cluster
	// matches zero rows (deny), so the presigned URL the caller returns can never target a different object
	// than the persisted descriptor completion will consume.
	// The claim and its publication-ledger rows commit in ONE transaction: the ledger records the attempt's
	// deterministic staging + candidate objects BEFORE the node holds any PUT URL, so a later completion whose
	// guarded transaction is lost (e.g. a concurrent duplicate that clears the attempt identity) can never leak
	// an uploaded/promoted object — the sweep collects it from the durable, identity-independent ledger row.
	err = database.WithRetryablePostgresTx(ctx, dbh, nil, func(tx *sql.Tx) error {
		claimed = false
		n, execErr := foghorndb.New(tx).ClaimFreezeAttempt(ctx, foghorndb.ClaimFreezeAttemptParams{
			ArtifactHash: assetHash, SyncRequestID: sql.NullString{String: requestID, Valid: true}, SyncNodeID: sql.NullString{String: nodeID, Valid: true},
			TenantID: tenantID, StorageClusterID: storageCluster, SyncObjectKey: sql.NullString{String: objectKey, Valid: true}, BackendID: sql.NullString{String: localBID, Valid: true},
		})
		if execErr != nil {
			return execErr
		}
		if n == 0 {
			return errTxRollbackNoop // nothing claimed → rollback, no ledger rows
		}
		if lErr := RecordFreezePublicationLedgerTx(ctx, tx, assetHash, tenantID, requestID, objectKey); lErr != nil {
			return lErr // ledger record failed → rollback the claim too (fail closed; the caller retries)
		}
		claimed = true
		return nil
	})
	if errors.Is(err, errTxRollbackNoop) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return claimed, nil
}

// claimDtshAttempt records the outstanding incremental-.dtsh sync attempt (request + node) on an
// ALREADY-SYNCED artifact BEFORE the DtshSyncRequest is dispatched, so the completion can be
// authenticated the same way a freeze/sync completion is. It is TENANT-SCOPED (a claim can never touch
// another tenant's artifact) and claimable only when the main upload is 'synced' and the index either
// isn't stored yet or is older than indexVersion (an unknown stored version is older than any known one).
// A stored index stays in use until its replacement is published. It refuses to steal a live attempt owned by a DIFFERENT request/node, and — so a
// node re-reporting the same missing .dtsh every ~10s can't hammer a failed attempt — a 'failed'
// attempt is re-claimable ONLY after a backoff that GROWS with dtsh_failure_count (30s per prior
// failure, capped at 10min). A truly stuck 'in_progress' attempt (node died mid-upload) self-heals
// after 10min. Returns claimed=false (deny) on a DB error or an unclaimable row.
func claimDtshAttempt(ctx context.Context, assetHash, requestID, nodeID, tenantID, mediaKey string, indexVersion sql.NullInt64) (claimed bool, err error) {
	if db == nil {
		return false, nil
	}
	if requestID == "" || nodeID == "" || tenantID == "" || mediaKey == "" {
		return false, nil // incomplete identity → fail closed
	}
	// Same live-copy contract as the main freeze claim, PLUS a kind-specific published-lifecycle gate that
	// matches the durable chk_active_dtsh_state constraint: the artifact must be in its legitimate synced
	// state (clip/vod='ready') — never a NULL/processing/failed/requested row — AND THIS node must still hold
	// a complete, non-orphaned copy, so a late .dtsh dispatch can't target a terminal/in-flight artifact or a
	// node that no longer owns the bytes. The one node without a copy that may upload is the one that just
	// completed this tenant's index job for the artifact: its assignment, not its read access, allows it.
	//
	// One transaction: the CTE snapshots (FOR UPDATE) the PREVIOUS attempt id + descriptor before the guarded
	// UPDATE overwrites the identity, so that when this claim REPLACES a different, stale (>10min) in_progress
	// attempt, that attempt's (possibly-uploaded) .dtsh staging object is durably enqueued for deletion rather
	// than leaked. (The main freeze has no equivalent here because stale-freeze recovery resets + enqueues the
	// prior attempt before it becomes re-claimable.)
	err = database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		claimed = false
		row, qErr := foghorndb.New(tx).ClaimDtshAttempt(ctx, foghorndb.ClaimDtshAttemptParams{
			ArtifactHash: assetHash, DtshSyncRequestID: sql.NullString{String: requestID, Valid: true},
			DtshSyncNodeID: sql.NullString{String: nodeID, Valid: true}, TenantID: tenantID, IndexVersion: indexVersion, MediaKey: mediaKey,
		})
		if errors.Is(qErr, sql.ErrNoRows) {
			return errTxRollbackNoop // not claimable
		}
		if qErr != nil {
			return qErr
		}
		objectKey, prevReq := row.ObjectKey, row.OldRequest
		if prevReq != "" && prevReq != requestID && objectKey != "" {
			// The superseded prior attempt may have uploaded its .dtsh staging AND had its versioned candidate
			// promoted before it lost the race — enqueue both so neither leaks.
			if eErr := EnqueueDtshAttemptGarbageTx(ctx, tx, objectKey, prevReq); eErr != nil {
				return eErr
			}
		}
		claimed = true
		return nil
	})
	if errors.Is(err, errTxRollbackNoop) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return claimed, nil
}

// clearDtshAttempt releases a claimed .dtsh attempt back to a retryable 'failed' state (identity
// cleared, failure count bumped) — used when the request could not even be dispatched, so the next
// node report re-triggers it instead of leaving a phantom in_progress attempt.
func clearDtshAttempt(ctx context.Context, assetHash, requestID, nodeID, tenantID string) {
	if db == nil || tenantID == "" {
		return
	}
	// One transaction: release the claim AND durably enqueue the .dtsh staging object AND its versioned
	// candidate for cleanup. The dispatch failure is AMBIGUOUS (the node may have received the request and
	// uploaded the .dtsh to its staging key despite the send error, and a concurrent completion may even have
	// promoted the candidate before losing the CAS), so clearing the only identity without scheduling those
	// keys would leak them — stale recovery would never see them (this row is already synced, not freezing).
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		objectKey, qErr := foghorndb.New(tx).ClearDtshAttempt(ctx, foghorndb.ClearDtshAttemptParams{
			ArtifactHash: assetHash, DtshSyncRequestID: sql.NullString{String: requestID, Valid: true},
			DtshSyncNodeID: sql.NullString{String: nodeID, Valid: true}, TenantID: tenantID,
		})
		if errors.Is(qErr, sql.ErrNoRows) {
			return errTxRollbackNoop // nothing to release (already cleared / re-claimed); the >10min stale recovery still covers it
		}
		if qErr != nil {
			return &stagedTxError{stage: "release", err: qErr}
		}
		if objectKey != "" {
			if eErr := EnqueueDtshAttemptGarbageTx(ctx, tx, objectKey, requestID); eErr != nil {
				return &stagedTxError{stage: "enqueue", err: eErr}
			}
		}
		return nil
	})
	if err == nil || errors.Is(err, errTxRollbackNoop) || registry == nil {
		return
	}
	var staged *stagedTxError
	switch {
	case errors.As(err, &staged) && staged.stage == "release":
		registry.log.WithError(staged.err).WithField("asset_hash", assetHash).Warn("clearDtshAttempt: best-effort release failed (row stays in_progress; >10min stale re-claim recovers)")
	case staged != nil:
		registry.log.WithError(staged.err).WithField("asset_hash", assetHash).Warn("clearDtshAttempt: enqueue .dtsh cleanup failed (row stays in_progress; >10min stale re-claim recovers)")
	default:
		registry.log.WithError(err).WithField("asset_hash", assetHash).Warn("clearDtshAttempt: begin/commit failed (row stays in_progress; >10min stale re-claim recovers)")
	}
}

// stagedTxError tags a transaction-body failure with the step that failed, so callers can log the
// step after the retrying transaction helper has rolled back. Unwrap keeps SQLSTATE classification.
type stagedTxError struct {
	stage string
	err   error
}

func (e *stagedTxError) Error() string { return e.err.Error() }
func (e *stagedTxError) Unwrap() error { return e.err }

// applyDtshCompletionFailure attributes a FAILED completion to the persisted .dtsh attempt (request +
// node). A .dtsh sync runs on an already-synced row, so its failure never matches the main-upload
// guard and would otherwise be silently dropped; matching the dtsh attempt identity records the
// failure (retryable 'failed' + backoff counter) and clears the attempt so the next node report can
// re-trigger it. Returns handled=true when this completion was a known dtsh attempt (so the caller
// does NOT also run the main-upload failure guard).
func applyDtshCompletionFailure(ctx context.Context, assetHash, reportingNodeID, requestID, errorMsg, tenantID string, logger logging.Logger) (handled bool) {
	if db == nil || requestID == "" || reportingNodeID == "" || tenantID == "" {
		return false
	}
	var recognized bool
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		recognized = false
		// Clear the attempt and RETURN the descriptor so the .dtsh staging object (which the node may have
		// uploaded despite reporting failure) AND its versioned candidate (a completion may have promoted it before
		// the row lost the CAS) are durably enqueued for deletion on the SAME transaction.
		objectKey, qErr := foghorndb.New(tx).FailDtshAttempt(ctx, foghorndb.FailDtshAttemptParams{
			ArtifactHash: assetHash, DtshSyncRequestID: sql.NullString{String: requestID, Valid: true},
			DtshSyncNodeID: sql.NullString{String: reportingNodeID, Valid: true}, ErrorMessage: errorMsg, TenantID: tenantID,
		})
		if errors.Is(qErr, sql.ErrNoRows) {
			return errTxRollbackNoop // not a recognized dtsh attempt → let the main-upload failure guard handle it
		}
		if qErr != nil {
			return &stagedTxError{stage: "record", err: qErr}
		}
		if objectKey != "" {
			if eErr := EnqueueDtshAttemptGarbageTx(ctx, tx, objectKey, requestID); eErr != nil {
				return &stagedTxError{stage: "enqueue", err: eErr}
			}
		}
		recognized = true
		return nil
	})
	if errors.Is(err, errTxRollbackNoop) {
		return false
	}
	if err != nil {
		var staged *stagedTxError
		switch {
		case errors.As(err, &staged) && staged.stage == "record":
			logger.WithError(staged.err).WithField("asset_hash", assetHash).Error("failed to record dtsh sync failure")
		case staged != nil:
			logger.WithError(staged.err).WithField("asset_hash", assetHash).Error("failed to enqueue .dtsh cleanup on failure")
		default:
			logger.WithError(err).WithField("asset_hash", assetHash).Error("failed to begin or commit dtsh sync failure tx")
		}
		return false
	}
	if !recognized {
		return false
	}
	incArtifactSyncOutcome("dtsh_failed")
	logger.WithFields(logging.Fields{"asset_hash": assetHash, "request_id": requestID, "node_id": reportingNodeID, "error": errorMsg}).
		Warn("Incremental .dtsh sync failed; attempt recorded as retryable")
	return true
}

// processFreezeProgress handles freeze progress updates from Helmsman
func processFreezeProgress(progress *ipcpb.FreezeProgress, nodeID string, logger logging.Logger) {
	logger.WithFields(logging.Fields{
		"request_id":     progress.GetRequestId(),
		"asset_hash":     progress.GetAssetHash(),
		"percent":        progress.GetPercent(),
		"bytes_uploaded": progress.GetBytesUploaded(),
		"node_id":        nodeID,
	}).Debug("Freeze progress update")
	renewFreezeAttempt(progress, nodeID, logger)
}

// SendFreezeRequest sends a proactive FreezeRequest to the given node, relaying via HA if needed.
func SendFreezeRequest(nodeID string, req *ipcpb.FreezeRequest) error {
	err := SendLocalFreezeRequest(nodeID, req)
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	return relayFailure(err, commandRelay.forward(context.Background(), &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_Freeze{Freeze: req},
	}))
}

func SendLocalFreezeRequest(nodeID string, req *ipcpb.FreezeRequest) error {
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	// AUTHORITATIVE admission gate. This is the FINAL owning send for a staged, server-minted freeze — both
	// the local reconciler dispatch and an HA-relayed proactive freeze terminate here on the instance that
	// owns the connection. The reconciler's pre-check is only advisory (it deliberately proceeds for
	// peer-owned nodes, and a node can reconnect with an older protocol between the pre-check and this send),
	// so the CURRENT session's declared protocol MUST be validated here, immediately before transmitting.
	// Fail closed with a non-relayable error (shouldRelay leaves a present-but-old conn un-relayed) so an old
	// sidecar can never receive a staged freeze it would mishandle.
	if !c.features().MultipartFreeze {
		return ErrFreezeProtocolUnsupported
	}
	// FENCE dispatch to THIS connection generation: hold sendGate across the superseded check AND the Send, so
	// retirement (which sets superseded under the same gate) cannot interleave. Either this send completes on a
	// still-current connection, or it observes superseded and aborts with a non-relayable error — never a Send
	// over a connection a reconnect already retired.
	c.sendGate.Lock()
	defer c.sendGate.Unlock()
	if c.superseded.Load() || !connIsCurrentlyRegistered(nodeID, c) {
		return ErrConnSuperseded
	}
	msg := &ipcpb.ControlMessage{
		RequestId: req.RequestId,
		Payload:   &ipcpb.ControlMessage_FreezeRequest{FreezeRequest: req},
		SentAt:    timestamppb.Now(),
	}
	return c.stream.Send(msg)
}

func SendLocalDtshSyncRequest(nodeID string, req *ipcpb.DtshSyncRequest) error {
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	// FENCE dispatch to THIS connection generation (see SendLocalFreezeRequest): a .dtsh sync stages a versioned
	// index the node PUTs, so a send over a reconnect-retired connection would dispatch work the old session
	// can't complete. Hold sendGate across the superseded check + registry-generation recheck AND the Send.
	c.sendGate.Lock()
	defer c.sendGate.Unlock()
	if c.superseded.Load() || !connIsCurrentlyRegistered(nodeID, c) {
		return ErrConnSuperseded
	}
	msg := &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_DtshSyncRequest{DtshSyncRequest: req},
		SentAt:  timestamppb.Now(),
	}
	return c.stream.Send(msg)
}

// SendDtshSyncRequest sends a DtshSyncRequest to the given node, relaying via HA if needed.
func SendDtshSyncRequest(nodeID string, req *ipcpb.DtshSyncRequest) error {
	err := SendLocalDtshSyncRequest(nodeID, req)
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	return relayFailure(err, commandRelay.forward(context.Background(), &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_DtshSync{DtshSync: req},
	}))
}

func SendLocalStopSessions(nodeID string, req *ipcpb.StopSessionsRequest) error {
	return SendLocalStopSessionsContext(context.Background(), nodeID, req)
}

// SendStopSessions sends a StopSessionsRequest to the given node, relaying via HA if needed.
func SendStopSessions(nodeID string, req *ipcpb.StopSessionsRequest) error {
	return SendStopSessionsContext(context.Background(), nodeID, req)
}

func SendStopSessionsContext(ctx context.Context, nodeID string, req *ipcpb.StopSessionsRequest) error {
	err := SendLocalStopSessionsContext(ctx, nodeID, req)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	return relayFailure(err, commandRelay.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_StopSessions{StopSessions: req},
	}))
}

// SendLocalInvalidateSessions sends an InvalidateSessionsRequest to a Helmsman
// that has its bidirectional stream attached to this Foghorn instance.
//
// invalidate_sessions does NOT disconnect viewers — it tells MistServer to
// re-run USER_NEW for active sessions on the listed streams. Viewers whose
// tokens still pass the (refreshed) policy continue with a brief reconnect
// blip; viewers whose tokens are now invalid are denied.
func SendLocalInvalidateSessions(nodeID string, req *ipcpb.InvalidateSessionsRequest) error {
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	msg := &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_InvalidateSessionsRequest{InvalidateSessionsRequest: req},
		SentAt:  timestamppb.Now(),
	}
	return c.stream.Send(msg)
}

// SendInvalidateSessions sends an InvalidateSessionsRequest to the given node,
// relaying through Foghorn HA if the stream is held by a peer instance.
func SendInvalidateSessions(nodeID string, req *ipcpb.InvalidateSessionsRequest) error {
	err := SendLocalInvalidateSessions(nodeID, req)
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	return relayFailure(err, commandRelay.forward(context.Background(), &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_InvalidateSessions{InvalidateSessions: req},
	}))
}

// SendLocalActivatePushTargets dispatches push-target activation over THIS replica's control
// connection only — deliberately no HA relay: the admission-effects worker tracks the targets in
// its process-local status map immediately before this send, and PUSH_OUT_START/PUSH_END
// attribution resolves against that map on the connection-owner replica, so tracking and dispatch
// must stay on one replica. Gated to THIS connection generation: the superseded check and the Send
// are atomic under sendGate, so a reconnect moving the node to another replica between the worker's
// ownership check and this send fails the dispatch (the obligation retries on the new owner, which
// re-tracks) instead of transmitting over a retired stream.
func SendLocalActivatePushTargets(ctx context.Context, nodeID string, req *ipcpb.ActivatePushTargets) error {
	if err := CheckLocalRestreamAttemptSupport(nodeID); err != nil {
		return err
	}
	if err := CheckLocalRestreamTrackPolicySupport(nodeID, req); err != nil {
		return err
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	if req == nil || strings.TrimSpace(req.GetActivationAttempt()) == "" {
		incRestreamReconcile("activate", "missing_attempt")
		return status.Error(codes.FailedPrecondition, "restream activation attempt is required")
	}
	msg := &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_ActivatePushTargets{ActivatePushTargets: req},
		SentAt:  timestamppb.Now(),
	}
	err := sendOnConnBounded(ctx, nodeID, c, msg, 5*time.Second)
	if err != nil {
		incRestreamReconcile("activate", "dispatch_failed")
	} else {
		incRestreamReconcile("activate", "dispatched")
	}
	return err
}

// CheckLocalRestreamTrackPolicySupport prevents an older sidecar from silently
// ignoring a target's video choice during a rolling upgrade.
func CheckLocalRestreamTrackPolicySupport(nodeID string, req *ipcpb.ActivatePushTargets) error {
	if req == nil {
		return nil
	}
	needsPolicy := false
	for _, target := range req.GetTargets() {
		choice := strings.TrimSpace(target.GetVideoChoice())
		uri := strings.ToLower(strings.TrimSpace(target.GetTargetUri()))
		if choice != "" && choice != "AUTO" && (strings.HasPrefix(uri, "rtmp://") || strings.HasPrefix(uri, "rtmps://")) {
			needsPolicy = true
			break
		}
	}
	if !needsPolicy {
		return nil
	}
	if registry == nil {
		return ErrNotConnected
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	if c.protocolVersion < RestreamTrackPolicyProtocolMin {
		return status.Error(codes.FailedPrecondition, "edge sidecar upgrade required for restream video selection")
	}
	return nil
}

// CheckLocalRestreamAttemptSupport reports whether this replica's current
// authenticated control connection can echo the attempt fence required by a
// restream dispatch. Callers use the typed FailedPrecondition result to settle
// the current activation as a diagnosed configuration block while retaining
// its durable payload for replay after the node upgrades and reconnects.
func CheckLocalRestreamAttemptSupport(nodeID string) error {
	if registry == nil {
		incRestreamReconcile("activate", "not_connected")
		return ErrNotConnected
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		incRestreamReconcile("activate", "not_connected")
		return ErrNotConnected
	}
	if !c.features().RestreamAttemptFence {
		incRestreamReconcile("activate", "attempt_protocol_unsupported")
		return status.Error(codes.FailedPrecondition, "sidecar control-protocol version does not support restream activation attempts")
	}
	return nil
}

// SendLocalDeactivatePushTargets sends a DeactivatePushTargets message to a local Helmsman.
func SendLocalDeactivatePushTargets(ctx context.Context, nodeID string, req *ipcpb.DeactivatePushTargets) error {
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		incRestreamReconcile("deactivate", "not_connected")
		return ErrNotConnected
	}
	msg := &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_DeactivatePushTargets{DeactivatePushTargets: req},
		SentAt:  timestamppb.Now(),
	}
	// Caller-bounded like the other worker-driven dispatches. Retirement bounds the callback and
	// prevents queue growth; Helmsman's exact ended-generation fence protects a successor if the
	// already-running transport write surfaces late.
	err := sendOnConnBounded(ctx, nodeID, c, msg, 5*time.Second)
	if err != nil {
		incRestreamReconcile("deactivate", "dispatch_failed")
	} else {
		incRestreamReconcile("deactivate", "dispatched")
		if legacyRestreamTeardownCompletesOnDispatch(c.protocolVersion) {
			if settleErr := MarkOfflineTeardownDone(ctx, c.session().NodeID(), req.GetSourceGeneration()); settleErr != nil {
				incRestreamReconcile("deactivate", "legacy_settle_failed")
				return settleErr
			}
			incRestreamReconcile("deactivate", "legacy_dispatched")
		}
	}
	return err
}

func legacyRestreamTeardownCompletesOnDispatch(protocolVersion int32) bool {
	return protocolVersion < RestreamRevisionFenceProtocolMin
}

// SendDeactivatePushTargets sends DeactivatePushTargets to the given node, relaying via HA if needed.
func SendDeactivatePushTargets(ctx context.Context, nodeID string, req *ipcpb.DeactivatePushTargets) error {
	err := SendLocalDeactivatePushTargets(ctx, nodeID, req)
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	return relayFailure(err, commandRelay.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_DeactivatePushTargets{DeactivatePushTargets: req},
	}))
}

// ProcessConfigCacheUpdater updates the STREAM_PROCESS cache for an artifact.
// Used for Livepeer → local fallback: Helmsman tells Foghorn to cache the
// local-only config so the restarted push gets it via STREAM_PROCESS.
type ProcessConfigCacheUpdater func(artifactHash, processesJSON string)

var onProcessConfigCacheUpdate ProcessConfigCacheUpdater

// SetProcessConfigCacheUpdater registers the cache updater for Livepeer fallback.
func SetProcessConfigCacheUpdater(h ProcessConfigCacheUpdater) {
	onProcessConfigCacheUpdate = h
}

// clipPartialShortfallMs is the tolerance before a clip whose measured output
// is shorter than its requested span counts as partial. Mirrors Helmsman's
// maxRenditionSpanShortfallMs so the two sides agree on "materially shorter".
const clipPartialShortfallMs = 2000

// processingSpeedFromOutputs reconstructs the speed telemetry Helmsman
// attached to the job result outputs map (see processingSpeedTelemetry on the
// Helmsman side) for lifecycle enrichment. Returns nil stats when absent.
func processingSpeedFromOutputs(outputs map[string]string) (*ipcpb.ProcessingSpeedStats, *int64) {
	var wallMs *int64
	if raw := outputs["processing_wall_ms"]; raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			wallMs = &v
		}
	}
	if outputs["speed_source"] == "" {
		return nil, wallMs
	}
	pf := func(k string) float64 {
		v, err := strconv.ParseFloat(outputs[k], 64)
		if err != nil {
			return 0
		}
		return v
	}
	pu := func(k string) uint32 {
		v, err := strconv.ParseUint(outputs[k], 10, 32)
		if err != nil {
			return 0
		}
		return uint32(v)
	}
	stats := &ipcpb.ProcessingSpeedStats{
		Ticks:            pu("speed_ticks"),
		SpeedMin:         pf("speed_min_x"),
		SpeedAvg:         pf("speed_avg_x"),
		SpeedMax:         pf("speed_max_x"),
		HardSlowTicks:    pu("hard_slow_ticks"),
		RegularSlowTicks: pu("regular_slow_ticks"),
		RampUps:          pu("ramp_ups"),
		LockoutTicks:     pu("lockout_ticks"),
		StaleHoldTicks:   pu("stale_hold_ticks"),
	}
	if raw := outputs["drain_ms"]; raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			stats.DrainMs = &v
		}
	}
	return stats, wallMs
}

// processProcessingJobResult handles job completion/failure results from Helmsman. deliveryErr is set when
// the job's terminal or requeue transaction did not commit, so the result must be delivered again; ignored,
// duplicate and chapter-finalize results (attempt-fenced, re-driven by their own sweep) settle with nil.
// errCompletionWithoutOutput rolls back a completion that produced no output so the job is failed instead.
var errCompletionWithoutOutput = errors.New("completed processing result carried no output path")

// errCompletionWithoutTracks refuses a completion of media-publishing work that
// carries no track summary: nothing shows the output holds its input's media.
// Every Helmsman that sends a completed VOD, clip or chapter result sends its
// validated RECORDING_END tracks, so the refusal is retried, never published.
var errCompletionWithoutTracks = errors.New("completion carried no track summary")

// clipCutSpanMs is the media span a clip's tracks must cover: the staged cut
// Helmsman measured (the readiness duration_ms output, the media the live
// buffer still held) or, without one, the requested range.
func clipCutSpanMs(outputs map[string]string, requestedStartUnix, requestedStopUnix int64) int64 {
	if cut, err := strconv.ParseInt(outputs["duration_ms"], 10, 64); err == nil && cut > 0 {
		return cut
	}
	if requestedStopUnix > requestedStartUnix {
		return (requestedStopUnix - requestedStartUnix) * 1000
	}
	return 0
}

func processProcessingJobResult(result *ipcpb.ProcessingJobResult, nodeID string, logger logging.Logger) (deliveryErr error) {
	fields := logging.Fields{
		"job_id":  result.GetJobId(),
		"status":  result.GetStatus(),
		"node_id": nodeID,
	}

	if db == nil {
		logger.WithFields(fields).Error("DB not configured for processing job result")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	jobStatus := result.GetStatus()

	capacityCause := result.GetOutputs()[mist.ProcessingResultRetryCause]
	if jobStatus == "completed" || jobStatus == "failed" || (jobStatus == "retryable" && capacityCause != mist.ProcessingRetryCauseMemoryPressure && capacityCause != mist.ProcessingRetryCauseMemoryNodeTooSmall && capacityCause != mist.ProcessingRetryCauseSlotsFull) {
		defer func() {
			if deliveryErr == nil {
				NotifyProcessingCapacity(nodeID)
			}
		}()
	}

	// Chapter finalization jobs use an attempt-fenced string job_id
	// ("chapter-finalize-v2-<attempt>-<chapter_id>")
	// and have no row in foghorn.processing_jobs (its job_id is UUID). Route
	// them through a dedicated handler that advances chapter state + registers
	// the chapter VOD artifact without touching the processing_jobs table.
	if chapterID, attempt, ok := chapterFinalizeIdentityFromJobID(result.GetJobId()); ok {
		handleChapterFinalizeResult(ctx, chapterID, jobStatus, attempt, result, nodeID, logger)
		return
	}

	tenantEcho := strings.ToLower(strings.TrimSpace(result.GetOutputs()[mist.ProcessingResultTenantID]))
	if jobStatus == "cache_update" || jobStatus == "completed" || jobStatus == "failed" || jobStatus == "retryable" {
		if tenantEcho == "" {
			return fmt.Errorf("processing result requires tenant_id")
		}
		fields["tenant_id"] = tenantEcho
	}

	if raw := result.GetOutputs()[mist.ProcessingSourceProbeParam]; raw != "" {
		var probe mist.ProcessingSourceProbe
		if err := json.Unmarshal([]byte(raw), &probe); err != nil {
			return fmt.Errorf("invalid source probe: %w", err)
		}
		if _, err := mist.DecodeProcessingSourceProbe(raw, probe.SourceKey); err != nil {
			return err
		}
		tenant := strings.ToLower(strings.TrimSpace(result.GetOutputs()[mist.ProcessingResultTenantID]))
		if tenant == "" {
			return fmt.Errorf("source probe update requires tenant_id")
		}
		n, err := foghorndb.New(db).UpdateProcessingSourceProbe(ctx, foghorndb.UpdateProcessingSourceProbeParams{JobID: result.GetJobId(), TenantID: tenant, NodeID: sql.NullString{String: nodeID, Valid: true}, SourceProbe: json.RawMessage(raw)})
		if err != nil {
			return fmt.Errorf("persist source probe: %w", err)
		}
		if n == 0 {
			return nil
		}
	}

	switch jobStatus {
	case "memory_released":
		NotifyProcessingCapacity(nodeID)
		return nil
	case "cache_update":

		artifactHash := result.GetOutputs()["artifact_hash"]
		processesJSON := result.GetOutputs()["processes_json"]
		if artifactHash != "" && processesJSON != "" {
			if err := mist.CheckProcessesConfig(processesJSON); err != nil {
				logger.WithError(err).WithFields(fields).Warn("Refusing a process config reported by a processing node")
				return nil
			}
			// Bind to the EXACT reported job owned by the reporting node: full (job_id, artifact, node, active)
			// identity. Keying on (artifact_hash, node) alone would rewrite every sibling active job for the
			// same artifact on that node (active jobs are not unique by artifact); a foreign node, or a job not
			// dispatched to the reporting node, matches nothing.
			required := int64(0)
			if raw := result.GetOutputs()[mist.ProcessingRequiredMemoryBytes]; raw != "" {
				var parseErr error
				required, parseErr = strconv.ParseInt(raw, 10, 64)
				if parseErr != nil || required < 0 {
					return fmt.Errorf("invalid processing memory requirement %q", raw)
				}
			}
			reserved := int64(0)
			if raw := result.GetOutputs()[mist.ProcessingReservedMemoryBytes]; raw != "" {
				value, err := strconv.ParseInt(raw, 10, 64)
				if err != nil || value < 0 {
					return fmt.Errorf("invalid reserved processing memory %q", raw)
				}
				reserved = value
			}

			n, err := foghorndb.New(db).UpdateProcessingJobCache(ctx, foghorndb.UpdateProcessingJobCacheParams{MemoryReservedBytes: reserved, RequiredMemoryBytes: required, TenantID: strings.ToLower(strings.TrimSpace(result.GetOutputs()[mist.ProcessingResultTenantID])),
				JobID: result.GetJobId(), ArtifactHash: sql.NullString{String: artifactHash, Valid: true},
				ProcessesJson: sql.NullString{String: processesJSON, Valid: true}, ProcessingNodeID: sql.NullString{String: nodeID, Valid: true},
			})
			if err != nil {
				logger.WithError(err).WithField("artifact_hash", artifactHash).Warn("Failed to persist processing process config update")
				return fmt.Errorf("persist processing admission: %w", err)
			}
			if n == 0 {
				logger.WithFields(fields).WithField("artifact_hash", artifactHash).Warn("Ignoring cache_update for a job not assigned to the reporting node")
				return
			}
			if onProcessConfigCacheUpdate != nil {
				onProcessConfigCacheUpdate(artifactHash, processesJSON)
			}
			NotifyProcessingCapacity(nodeID)
			NotifyCatalogDirty()
			logger.WithField("artifact_hash", artifactHash).Info("Updated process config for Livepeer fallback")
		}
		return
	case "completed":
		var outputMeta *string
		if len(result.GetOutputs()) > 0 {
			if b, mErr := json.Marshal(result.GetOutputs()); mErr == nil {
				s := string(b)
				outputMeta = &s
			} else {
				logger.WithError(mErr).WithFields(fields).Warn("Failed to marshal completion outputs; storing null output_metadata")
			}
		}

		// The terminal transition is ONE transaction: artifact readiness + duration + tracks +
		// vod_metadata + origin placement (with its node-copy event) + lifecycle enqueue commit
		// together, and the job is marked completed LAST. Any failure rolls back, leaving the job
		// dispatched/processing so stale recovery retries — a completed job is never left with an
		// unready/unregistered artifact. In-memory state + reconciler wake happen only post-commit.
		// Artifact terminal state (only when there's a produced output); captured for the
		// post-commit side effects.
		outputPath := result.GetOutputPath()
		var (
			haveArtifact                                   bool
			artifactHash, artifactType, tenantID, streamID string
			streamInternalName, newFormat                  string
			sizeBytes, actualDurationMs                    int64
			partial                                        bool
			rebuiltIndex                                   bool
		)
		// The stream-id lookup is a network call; resolve it at most once across transaction replays.
		var resolvedStreamID string
		streamIDResolved := false
		var refusedOutput error
		txErr := database.WithRetryablePostgresTx(ctx, db, nil, func(completionTx *sql.Tx) error {
			refusedOutput = nil
			haveArtifact, artifactHash, artifactType, tenantID, streamID = false, "", "", "", ""
			streamInternalName, newFormat, sizeBytes, actualDurationMs, partial = "", "", 0, 0, false
			rebuiltIndex = false

			// Lock the job and confirm it is still active. A cancelled/deleted job or a duplicate
			// (already-completed) result is a no-op — no resurrection.
			q := foghorndb.New(completionTx)
			job, lockErr := q.LockProcessingJobForCompletion(ctx, foghorndb.LockProcessingJobForCompletionParams{JobID: result.GetJobId(), TenantID: strings.ToLower(strings.TrimSpace(result.GetOutputs()[mist.ProcessingResultTenantID]))})
			if lockErr != nil {
				if errors.Is(lockErr, sql.ErrNoRows) {
					logger.WithFields(fields).Warn("Completion for unknown processing job; ignoring")
					return errTxRollbackNoop
				}
				return fmt.Errorf("lock processing job for completion: %w", lockErr)
			}
			jobStatusNow, assignedNode := job.Status.String, job.ProcessingNodeID
			if jobStatusNow != "dispatched" && jobStatusNow != "processing" {
				logger.WithFields(fields).Warn("Ignoring completion for a non-active processing job (cancelled, deleted, or duplicate)")
				return errTxRollbackNoop
			}
			// Bind the result to the node the job was dispatched to: the reporting node becomes the recorded
			// origin, so a mismatched node completing another's job would forge origin placement. Dispatch persists
			// processing_node_id (guarded, before the node can report) for EVERY node-dispatched job, so a
			// node-reported completion must carry a non-empty assignment that equals the reporting node. An empty
			// assignment is not a "nodeless" allowance — it is an unbound wildcard, so reject it (fail closed); a
			// genuinely internal/gateway completion would need its own non-node ingress.
			if assignedNode == "" || assignedNode != nodeID {
				logger.WithFields(fields).WithField("assigned_node", assignedNode).
					Warn("Ignoring completion whose reporting node does not match the assigned processing node")
				return errTxRollbackNoop
			}
			// A thumbnail job regenerates the thumbnails of a published asset; its output is the thumbnail
			// publication, so completing it leaves the asset's media, placement and lifecycle untouched.
			if job.JobType == mist.ProcessingJobTypeThumbnail {
				var outputMetadata sql.NullString
				if outputMeta != nil {
					outputMetadata = sql.NullString{String: *outputMeta, Valid: true}
				}
				return q.CompleteProcessingJob(ctx, foghorndb.CompleteProcessingJobParams{JobID: result.GetJobId(), OutputMetadata: outputMetadata})
			}
			// An index job rebuilt the index of a published asset. Completing it, with the node it was
			// assigned to, is what lets a node without the media upload that index afterwards.
			if job.JobType == mist.ProcessingJobTypeIndex {
				rebuiltIndex = true
				return q.CompleteProcessingJob(ctx, foghorndb.CompleteProcessingJobParams{JobID: result.GetJobId()})
			}
			// Every other completed result MUST carry a produced output path. An empty one is a malformed
			// report (truncated IPC, producer bug): blessing it as completed would strand the artifact
			// "processing" forever with no file, so the job fails terminally instead.
			if outputPath == "" {
				return errCompletionWithoutOutput
			}
			// A published VOD output replaces the uploaded original, which its first freeze deletes unless the
			// upload keeps it, and a clip is the only stored copy of media a live buffer no longer holds. The
			// output is accepted only when its track summary holds every media kind of its input (the readiness
			// outputs describe the processing input). Helmsman runs the same check before it reports; this one
			// also holds for nodes whose Helmsman does not. A completion without a track summary shows nothing
			// and is refused the same way.
			if !result.GetTracksPresent() {
				refusedOutput = errCompletionWithoutTracks
				return errTxRollbackNoop
			}
			if covErr := dvrpolicy.ChapterOutputCoverageError(result.GetTracks(),
				result.GetOutputs()["video_codec"] != "", result.GetOutputs()["audio_codec"] != "", 0, nil); covErr != nil {
				refusedOutput = covErr
				return errTxRollbackNoop
			}

			if outputPath != "" {
				var oldS3URL, oldFormat string
				var requestedStartUnix, requestedStopUnix int64
				// Lock the artifact row too. A lookup failure must NOT acknowledge the job — return
				// (rollback) so it retries.
				artifact, lookupErr := q.LockProcessingArtifactForCompletion(ctx, foghorndb.LockProcessingArtifactForCompletionParams{JobID: result.GetJobId(), TenantID: tenantEcho})
				if lookupErr != nil {
					// A GENUINELY missing artifact row (ErrNoRows: the row was hard-deleted, or the
					// job points at a hash with no artifact) must NOT be acknowledged as completed —
					// roll back so stale recovery retries, and a permanently-gone artifact bounds out
					// via max-retries → failed instead of a false "completed". This is distinct from a
					// row that EXISTS in a terminal/deleted state (soft-deleted mid-processing), which
					// the readiness UPDATE's affected==0 guard below handles by completing without
					// publication.
					if errors.Is(lookupErr, sql.ErrNoRows) {
						logger.WithFields(fields).Warn("Completion for a job whose artifact row is missing; rolling back to retry")
						return errTxRollbackNoop
					}
					return fmt.Errorf("look up artifact for completion: %w", lookupErr)
				}
				artifactHash, artifactType, tenantID, streamID, streamInternalName = artifact.ArtifactHash, artifact.ArtifactType, artifact.TenantID, artifact.StreamID, artifact.StreamInternalName
				oldS3URL, oldFormat, requestedStartUnix, requestedStopUnix = artifact.S3Url, artifact.Format, artifact.RequestedStartUnix, artifact.RequestedStopUnix
				// A clip's tracks are cut from one live buffer, so each written media track covers the cut
				// (dvrpolicy.ClipOutputSpanError); a VOD is judged by presence only above.
				if artifactType == "clip" {
					if spanErr := dvrpolicy.ClipOutputSpanError(result.GetTracks(), clipCutSpanMs(result.GetOutputs(), requestedStartUnix, requestedStopUnix)); spanErr != nil {
						refusedOutput = spanErr
						return errTxRollbackNoop
					}
				}
				if artifactHash != "" {
					_ = oldS3URL
					sizeBytes = result.GetOutputSizeBytes()
					newFormat = strings.TrimPrefix(filepath.Ext(outputPath), ".")
					actualDurationMs = result.GetMediaDurationMs()
					// A best-effort source (live buffer shallower than the requested range) legitimately
					// yields a shorter clip: it publishes as partial rather than failing.
					requestedSpanMs := (requestedStopUnix - requestedStartUnix) * 1000
					partial = actualDurationMs > 0 && requestedSpanMs > 0 &&
						requestedSpanMs-actualDurationMs > clipPartialShortfallMs

					// Authoritative A/V track capture; tracks_present gates replace-vs-preserve.
					tracksPresent := result.GetTracksPresent()
					tracksJSON, tErr := marshalRecordingTracks(result.GetTracks())
					if tErr != nil {
						logger.WithError(tErr).WithField("artifact_hash", artifactHash).Warn("Failed to marshal processed artifact tracks; leaving existing summary")
						tracksPresent = false
						tracksJSON = "[]"
					}

					// Claim readiness on the transaction. A row deleted/failed mid-processing matches
					// 0 (guard) — the job still completes, but nothing is published.
					if artifactType == "vod" {
						if err := stampVodOriginal(ctx, q, tenantID, artifactHash); err != nil {
							return err
						}
					}
					affected, dbErr := q.MarkProcessingArtifactReady(ctx, foghorndb.MarkProcessingArtifactReadyParams{
						Format: sql.NullString{String: newFormat, Valid: newFormat != ""}, ArtifactHash: artifactHash,
						SizeBytes: sql.NullInt64{Int64: sizeBytes, Valid: true}, DurationMs: actualDurationMs,
						Tracks: json.RawMessage(tracksJSON), TracksPresent: tracksPresent,
					})
					if dbErr != nil {
						return fmt.Errorf("update artifact readiness for %s: %w", artifactHash, dbErr)
					}
					if affected == 0 {
						logger.WithFields(fields).WithField("artifact_hash", artifactHash).Warn("Processed artifact no longer active (deleted/failed); completing job without publication")
					} else {
						haveArtifact = true

						// VOD metadata (codec/resolution/…) from Helmsman stream info — same tx.
						if artifactType == "vod" {
							o := result.GetOutputs()
							textArg := func(v string) sql.NullString { return sql.NullString{String: v, Valid: v != ""} }
							if mErr := q.UpdateCompletedVODMetadata(ctx, foghorndb.UpdateCompletedVODMetadataParams{
								ArtifactHash: artifactHash, DurationMs: textArg(o["duration_ms"]), Resolution: textArg(o["resolution"]),
								VideoCodec: textArg(o["video_codec"]), AudioCodec: textArg(o["audio_codec"]), BitrateKbps: textArg(o["bitrate_kbps"]),
								Width: textArg(o["width"]), Height: textArg(o["height"]), Fps: textArg(o["fps"]),
								AudioChannels: textArg(o["audio_channels"]), AudioSampleRate: textArg(o["audio_sample_rate"]),
							}); mErr != nil {
								return fmt.Errorf("update vod_metadata for %s: %w", artifactHash, mErr)
							}
						}
						// Origin placement + node-copy event — same tx. This node wrote the canonical file;
						// register as origin (is_complete=true) so it can serve peer-relay while it uploads.
						if err := RegisterOriginArtifactTx(ctx, completionTx, artifactHash, nodeID, outputPath, sizeBytes, true); err != nil {
							return fmt.Errorf("register origin artifact for %s: %w", artifactHash, err)
						}
						// Lifecycle enqueue in the SAME tx (durable outbox), regardless of Decklog conn.
						if artifactType == "clip" {
							if streamID == "" {
								if !streamIDResolved {
									resolvedStreamID = resolveLifecycleStreamID(ctx, streamInternalName)
									streamIDResolved = true
								}
								streamID = resolvedStreamID
							}
							clipData := &ipcpb.ClipLifecycleData{
								Stage:    ipcpb.ClipLifecycleData_STAGE_DONE,
								ClipHash: artifactHash,
								ProgressPercent: func() *uint32 {
									p := uint32(100)
									return &p
								}(),
								FilePath:        &outputPath,
								SizeBytes:       func() *uint64 { s := uint64(sizeBytes); return &s }(),
								CompletedAt:     func() *int64 { t := time.Now().Unix(); return &t }(),
								NodeId:          &nodeID,
								StorageLocation: func() *string { v := "local"; return &v }(),
								SyncStatus:      func() *string { v := "pending"; return &v }(),
								HasLocalCopy:    func() *bool { v := true; return &v }(),
								IsSynced:        func() *bool { v := false; return &v }(),
								IsFinalized:     func() *bool { v := false; return &v }(),
							}
							if tenantID != "" {
								clipData.TenantId = &tenantID
							}
							if streamID != "" {
								clipData.StreamId = &streamID
							}
							if streamInternalName != "" {
								clipData.StreamInternalName = &streamInternalName
							}
							if actualDurationMs > 0 {
								durationSec := actualDurationMs / 1000
								clipData.DurationSec = &durationSec
							}
							if sp, wallMs := processingSpeedFromOutputs(result.GetOutputs()); sp != nil || wallMs != nil {
								clipData.ProcessingSpeed = sp
								clipData.ProcessingWallMs = wallMs
							}
							ready := &publicv1.ClipReady{
								Artifact:   artifactoutbox.ClipArtifact(artifactHash, streamID),
								DurationMs: max(actualDurationMs, 0),
								SizeBytes:  max(sizeBytes, 0),
							}
							if err := artifactoutbox.EnqueueClipTransitionTx(ctx, completionTx, clipData, ready); err != nil {
								return fmt.Errorf("enqueue clip lifecycle for %s: %w", artifactHash, err)
							}
						}
						if artifactType == "vod" {
							vodData := &ipcpb.VodLifecycleData{
								Status:          ipcpb.VodLifecycleData_STATUS_COMPLETED,
								VodHash:         artifactHash,
								FilePath:        &outputPath,
								SizeBytes:       func() *uint64 { s := uint64(sizeBytes); return &s }(),
								CompletedAt:     func() *int64 { t := time.Now().Unix(); return &t }(),
								NodeId:          &nodeID,
								ProgressPct:     func() *int32 { p := int32(100); return &p }(),
								StorageLocation: func() *string { v := "local"; return &v }(),
								SyncStatus:      func() *string { v := "pending"; return &v }(),
								HasLocalCopy:    func() *bool { v := true; return &v }(),
								IsSynced:        func() *bool { v := false; return &v }(),
								IsFinalized:     func() *bool { v := false; return &v }(),
							}
							if tenantID != "" {
								vodData.TenantId = &tenantID
							}
							if sp, wallMs := processingSpeedFromOutputs(result.GetOutputs()); sp != nil || wallMs != nil {
								vodData.ProcessingSpeed = sp
								vodData.ProcessingWallMs = wallMs
							}
							ready := &publicv1.UploadReady{
								Artifact:   artifactoutbox.UploadArtifact(artifactHash),
								DurationMs: max(actualDurationMs, 0),
								SizeBytes:  max(sizeBytes, 0),
							}
							if err := artifactoutbox.EnqueueVodTransitionTx(ctx, completionTx, vodData, ready); err != nil {
								return fmt.Errorf("enqueue vod lifecycle for %s: %w", artifactHash, err)
							}
						}
						_ = oldFormat
					} // end else (artifact published)
				} // end if artifactHash != ""
			} // end if outputPath != ""

			// Mark the job completed LAST, then commit the whole terminal transition atomically.
			var outputMetadata sql.NullString
			if outputMeta != nil {
				outputMetadata = sql.NullString{String: *outputMeta, Valid: true}
			}
			if err := q.CompleteProcessingJob(ctx, foghorndb.CompleteProcessingJobParams{JobID: result.GetJobId(), OutputMetadata: outputMetadata}); err != nil {
				return fmt.Errorf("mark job completed: %w", err)
			}
			return nil
		})
		if refusedOutput != nil {
			logger.WithError(refusedOutput).WithFields(fields).Error("Processing completion: output does not hold its input's media; not publishing it")
			return retryProcessingJob(ctx, result.GetJobId(), "output validation failed: "+refusedOutput.Error(), nodeID, logger, fields)
		}
		if errors.Is(txErr, errCompletionWithoutOutput) {
			return failProcessingJobOnDB(ctx, db, result.GetJobId(), "completed processing result carried no output path", nodeID, strings.ToLower(strings.TrimSpace(result.GetOutputs()[mist.ProcessingResultTenantID])), logger, fields)
		}
		if txErr != nil {
			if !errors.Is(txErr, errTxRollbackNoop) {
				logger.WithError(txErr).WithFields(fields).Error("Processing job completion did not commit; will retry")
				return fmt.Errorf("commit processing job completion: %w", txErr)
			}
			return
		}
		logger.WithFields(fields).Info("Processing job completed")
		if rebuiltIndex {
			go syncRebuiltIndex(result.GetJobId(), tenantEcho, nodeID, result.GetOutputs(), logger)
		}

		// After commit: in-memory state + reconciler wake (best-effort, not part of durability).
		if haveArtifact {
			state.DefaultManager().AddNodeArtifact(nodeID, &ipcpb.StoredArtifact{
				ClipHash:   artifactHash,
				FilePath:   outputPath,
				SizeBytes:  uint64(sizeBytes),
				CreatedAt:  time.Now().Unix(),
				Format:     newFormat,
				Role:       ipcpb.StoredArtifact_ROLE_ORIGIN,
				IsComplete: true,
			})
			if partial {
				logger.WithFields(logging.Fields{"artifact_hash": artifactHash, "actual_duration_ms": actualDurationMs}).Warn("Clip published partial: source covered less than the requested range")
			}
			NotifyArtifactMapUpdated(nodeID)
		}

	case "failed":
		return failProcessingJobWithReasonOnDB(ctx, db, result.GetJobId(), result.GetError(), nodeID, strings.ToLower(strings.TrimSpace(result.GetOutputs()[mist.ProcessingResultTenantID])), processingResultFailureReason(result), logger, fields)

	case "retryable":

		if cause := result.GetOutputs()[mist.ProcessingResultRetryCause]; cause == mist.ProcessingRetryCauseMemoryPressure || cause == mist.ProcessingRetryCauseMemoryNodeTooSmall || cause == mist.ProcessingRetryCauseNodeUnavailable || cause == mist.ProcessingRetryCauseSlotsFull {
			return requeueCapacityDeferredProcessingJob(ctx, result.GetJobId(), result.GetError(), nodeID, logger, fields, result.GetOutputs())
		}
		if result.GetOutputs()[mist.ProcessingResultRetryCause] == mist.ProcessingRetryCauseSourceStall {
			return requeueStalledProcessingJob(ctx, result.GetJobId(), result.GetError(), nodeID, logger, fields)
		}
		return retryProcessingJob(ctx, result.GetJobId(), result.GetError(), nodeID, logger, fields)

	default:
		logger.WithFields(fields).Warn("Unknown processing job result status")
		return
	}
	return nil
}

// ProcessingMaxRetries is the retry budget of a processing job: stale-lease
// recovery, lost-job recovery and retryable node failures all draw from it.
const ProcessingMaxRetries = 3

func requeueCapacityDeferredProcessingJob(ctx context.Context, jobID, reason, reportingNode string, logger logging.Logger, fields logging.Fields, outputs map[string]string) error {
	if strings.TrimSpace(outputs[mist.ProcessingResultTenantID]) == "" {
		return fmt.Errorf("processing capacity deferral requires tenant_id")
	}

	required := int64(0)
	if raw := outputs[mist.ProcessingRequiredMemoryBytes]; raw != "" {
		var parseErr error
		required, parseErr = strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || required < 0 {
			return fmt.Errorf("invalid processing memory requirement %q", raw)
		}
	}
	floor := int64(0)
	if raw := outputs[mist.ProcessingOOMRequiredMemoryBytes]; raw != "" {
		var parseErr error
		floor, parseErr = strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || floor <= 0 || outputs[mist.ProcessingResultRetryCause] != mist.ProcessingRetryCauseMemoryPressure {
			return fmt.Errorf("invalid processing OOM floor %q", raw)
		}
	}
	policy := outputs[mist.ProcessingMemoryPolicy]
	if err := mist.CheckProcessesConfig(policy); err != nil {
		// The job keeps its stored config; the next node must not run this one.
		logger.WithError(err).WithFields(fields).Warn("Refusing a process config reported by a processing node")
		policy = ""
	}
	if policy != "" {
		if _, parseErr := mist.ProcessingMemoryDefaults(policy, 1); parseErr != nil {
			return fmt.Errorf("invalid processing memory policy: %w", parseErr)
		}
	}
	tooSmall := outputs[mist.ProcessingResultRetryCause] == mist.ProcessingRetryCauseMemoryNodeTooSmall
	var budget *uint64
	if raw := outputs[mist.ProcessingNodeMemoryBudget]; raw != "" {
		value, parseErr := strconv.ParseUint(raw, 10, 64)
		if parseErr != nil {
			return fmt.Errorf("invalid processing memory budget %q", raw)
		}
		budget = &value
	}

	unavailable := outputs[mist.ProcessingResultRetryCause] == mist.ProcessingRetryCauseNodeUnavailable || outputs[mist.ProcessingResultRetryCause] == mist.ProcessingRetryCauseSlotsFull
	n, err := foghorndb.New(db).RequeueCapacityDeferredProcessingJob(ctx, foghorndb.RequeueCapacityDeferredProcessingJobParams{NodeUnavailable: unavailable, NodeTooSmall: tooSmall, RequiredMemoryBytes: required, MemoryFloorBytes: floor, TenantID: strings.ToLower(strings.TrimSpace(outputs[mist.ProcessingResultTenantID])), ProcessesJson: policy, ErrorMessage: sql.NullString{String: reason, Valid: reason != ""}, JobID: jobID, NodeID: reportingNode})
	if err != nil {
		return fmt.Errorf("defer processing for memory capacity: %w", err)
	}
	if n == 0 {
		logger.WithFields(fields).Warn("Ignoring memory deferral from a job not assigned to this tenant and node")
		return nil
	}
	if budget != nil {
		state.DefaultManager().SetNodeProcessingMemoryBudget(reportingNode, *budget)
	}

	NotifyCatalogDirty()
	logger.WithFields(fields).Info("Processing job returned to queue pending node admission")
	return nil
}

// retryProcessingJob requeues a job its node reported as failed in a way a new
// attempt avoids (a producer replaced after the recording header, renditions
// that do not cover the source). The job keeps its persisted processes_json,
// so a job that fell back to the local ladder runs that ladder again. Once the
// budget is spent, or when the report does not match the job's assignment,
// the job fails like any other failure.
func retryProcessingJob(ctx context.Context, jobID, errMsg, reportingNode string, logger logging.Logger, fields logging.Fields) error {
	n, err := foghorndb.New(db).RequeueRetryableProcessingJob(ctx, foghorndb.RequeueRetryableProcessingJobParams{
		ErrorMessage: sql.NullString{String: errMsg, Valid: errMsg != ""},
		JobID:        jobID,
		NodeID:       sql.NullString{String: reportingNode, Valid: true},
		MaxRetries:   sql.NullInt32{Int32: ProcessingMaxRetries, Valid: true},
	})
	if err != nil {
		logger.WithError(err).WithFields(fields).Error("Retryable processing failure could not be requeued")
		return fmt.Errorf("requeue retryable processing job: %w", err)
	}
	if n == 0 {
		return failProcessingJobAtomic(ctx, jobID, errMsg, reportingNode, logger, fields)
	}
	NotifyCatalogDirty()
	logger.WithFields(fields).WithField("error", errMsg).Warn("Processing job requeued after a retryable failure")
	return nil
}

// ProcessingProgressStallTimeout is how long a processing job may go without media
// progress before it fails. Stale recovery applies it to an active attempt whose
// position stops advancing; Helmsman fails its own job after 3 minutes without media
// progress, and this backstop covers a Helmsman whose job goroutine is wedged but
// still renewing the lease. A run of attempts whose source read stalled is a run
// without media progress, so it is bounded by the same window when the source is
// not in the platform's own storage.
const ProcessingProgressStallTimeout = 20 * time.Minute

// processingSourceStallBackoffMax is the longest a job waits between attempts while
// its source stalls, and so the longest it waits after storage recovers.
const processingSourceStallBackoffMax = 10 * time.Minute

// requeueStalledProcessingJob requeues a job whose attempt failed because its source
// read stalled in storage or upstream. Such an attempt says nothing about the job, so
// it leaves the retry budget alone, and each requeue waits as long as the run of
// stalls has lasted so far, so a long outage is probed ever less often. An upload in
// the platform's storage is retried until the job's 24-hour deadline. An import or a
// clip, whose source is elsewhere, fails as timed out once the run has lasted
// ProcessingProgressStallTimeout.
func requeueStalledProcessingJob(ctx context.Context, jobID, errMsg, reportingNode string, logger logging.Logger, fields logging.Fields) error {
	n, err := foghorndb.New(db).RequeueStalledProcessingJob(ctx, foghorndb.RequeueStalledProcessingJobParams{
		ErrorMessage: sql.NullString{String: errMsg, Valid: errMsg != ""},
		StallWindow:  ProcessingProgressStallTimeout.String(),
		BackoffMax:   processingSourceStallBackoffMax.String(),
		JobID:        jobID,
		NodeID:       sql.NullString{String: reportingNode, Valid: true},
	})
	if err != nil {
		logger.WithError(err).WithFields(fields).Error("Stalled processing attempt could not be requeued")
		return fmt.Errorf("requeue stalled processing job: %w", err)
	}
	if n == 0 {
		return failProcessingJobAtomic(ctx, jobID, "source stalled for longer than the processing no-progress window: "+errMsg, reportingNode, logger, fields)
	}
	NotifyCatalogDirty()
	logger.WithFields(fields).WithField("error", errMsg).Warn("Processing job requeued after its source read stalled")
	return nil
}

// failProcessingJobAtomic drives a processing job to its terminal failed state as ONE
// transaction: the job is locked FOR UPDATE (so a cancelled/deleted/duplicate job is a
// no-op — no resurrection), marked failed, and — for clip/vod artifacts — the artifact is
// flipped to failed and the failure lifecycle is enqueued on the same tx. Either everything
// commits or nothing does, so a failed job is never left with an artifact still "processing"
// (the split-write hazard the pre-transaction path carried). A transient error rolls back and
// leaves the job active for stale recovery to retry.
const (
	processingFailureIgnoredUnknownJob    = "unknown_job"
	processingFailureIgnoredInactiveJob   = "inactive_job"
	processingFailureIgnoredUnassignedJob = "unassigned_job"
	processingFailureIgnoredNodeMismatch  = "node_mismatch"
)

// processingFailureIgnoreReason returns why a failure report cannot terminalize the job, or "".
// Only an active job's assigned node may fail it: a terminal job must not be resurrected into a
// second failure, and an empty assignment is an unbound wildcard, rejected fail-closed.
func processingFailureIgnoreReason(jobStatus, assignedNode, reportingNode string) string {
	switch {
	case jobStatus != "dispatched" && jobStatus != "processing":
		return processingFailureIgnoredInactiveJob
	case assignedNode == "":
		return processingFailureIgnoredUnassignedJob
	case reportingNode == "" || assignedNode != reportingNode:
		return processingFailureIgnoredNodeMismatch
	}
	return ""
}

// ProcessingFailureReason classifies a processing job's error for the public
// upload.failed / clip.failed events. Helmsman reports an unreachable source as
// "source unavailable: <status>", after the name of the stage that met it
// ("processing memory admission: ", "clip readiness failed: "); the
// stale-recovery and Helmsman timeouts name a stall, a timeout, or exhausted
// retries.
func ProcessingFailureReason(errMsg string) publicv1.MediaFailureReason {
	msg := strings.ToLower(strings.TrimSpace(errMsg))
	switch {
	case strings.HasPrefix(msg, "source unavailable:"), strings.Contains(msg, ": source unavailable:"):
		return publicv1.MediaFailureReason_MEDIA_FAILURE_REASON_SOURCE_UNAVAILABLE
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "stalled"),
		strings.Contains(msg, "no processing progress"), strings.Contains(msg, "max retries exceeded"):
		return publicv1.MediaFailureReason_MEDIA_FAILURE_REASON_TIMED_OUT
	}
	return publicv1.MediaFailureReason_MEDIA_FAILURE_REASON_PROCESSING_FAILED
}

func processingResultFailureReason(result *ipcpb.ProcessingJobResult) publicv1.MediaFailureReason {
	if result.GetOutputs()[mist.ProcessingResultFailureCause] == mist.ProcessingFailureCauseSourceUnavailable {
		return publicv1.MediaFailureReason_MEDIA_FAILURE_REASON_SOURCE_UNAVAILABLE
	}
	return ProcessingFailureReason(result.GetError())
}

func logProcessingFailureIgnored(logger logging.Logger, fields logging.Fields, reason, errMsg, reportingNode, assignedNode, jobStatus string) {
	incProcessingResultIgnored("failed", reason)
	logger.WithFields(fields).WithFields(logging.Fields{
		"ignore_reason":  reason,
		"reported_error": errMsg,
		"reporting_node": reportingNode,
		"assigned_node":  assignedNode,
		"job_status":     jobStatus,
	}).Warn("Ignoring processing job failure report")
}

func failProcessingJobAtomic(ctx context.Context, jobID, errMsg, reportingNode string, logger logging.Logger, fields logging.Fields) error {
	tenantID, ok := fields["tenant_id"].(string)
	if !ok || strings.TrimSpace(tenantID) == "" {
		return fmt.Errorf("processing failure requires tenant_id")
	}
	return failProcessingJobOnDB(ctx, db, jobID, errMsg, reportingNode, tenantID, logger, fields)
}

// FailUnplaceableProcessingJob settles an unassigned dispatch and its artifact in
// one transaction. The scheduler supplies the persisted tenant and job identity.
func FailUnplaceableProcessingJob(ctx context.Context, conn *sql.DB, jobID, tenantID, reason string, logger logging.Logger) error {
	if tenantID == "" {
		return errors.New("unplaceable processing job has no tenant")
	}
	return failProcessingJobOnDB(ctx, conn, jobID, reason, "", tenantID, logger, logging.Fields{"job_id": jobID})
}

func failProcessingJobOnDB(ctx context.Context, conn *sql.DB, jobID, errMsg, reportingNode, expectedTenant string, logger logging.Logger, fields logging.Fields) error {
	return failProcessingJobWithReasonOnDB(ctx, conn, jobID, errMsg, reportingNode, expectedTenant, ProcessingFailureReason(errMsg), logger, fields)
}

func failProcessingJobWithReasonOnDB(ctx context.Context, conn *sql.DB, jobID, errMsg, reportingNode, expectedTenant string, failureReason publicv1.MediaFailureReason, logger logging.Logger, fields logging.Fields) error {
	if strings.TrimSpace(expectedTenant) == "" {
		return fmt.Errorf("processing failure requires tenant_id")
	}
	// The stream-id lookup is a network call; resolve it at most once across transaction replays.
	var resolvedStreamID string
	streamIDResolved := false
	txErr := database.WithRetryablePostgresTx(ctx, conn, nil, func(tx *sql.Tx) error {
		// Lock the job and resolve its artifact in one shot. LEFT JOIN so a job with no artifact
		// row still returns its status; FOR UPDATE OF pj serializes against the completion path.
		q := foghorndb.New(tx)
		job, lookupErr := q.LockProcessingJobForFailure(ctx, foghorndb.LockProcessingJobForFailureParams{JobID: jobID, TenantID: expectedTenant})
		if lookupErr != nil {
			if errors.Is(lookupErr, sql.ErrNoRows) {
				logProcessingFailureIgnored(logger, fields, processingFailureIgnoredUnknownJob, errMsg, reportingNode, "", "")
				return errTxRollbackNoop
			}
			return fmt.Errorf("lock processing job for failure: %w", lookupErr)
		}
		jobStatusNow, assignedNode, artHash, artType := job.Status.String, job.ProcessingNodeID, job.ArtifactHash, job.ArtifactType
		tenantID, streamID, streamInternalName := job.TenantID, job.StreamID, job.StreamInternalName
		// Bind the failure to the assigned node so a foreign node cannot fail another node's job. Both callers
		// (the "failed" report and the internal empty-output→fail) pass the reporting connection's canonical node
		// id — the same id whichever Foghorn replica holds that node's control stream — and dispatch persists it
		// as processing_node_id, so the node holding the job is always accepted.
		reason := processingFailureIgnoreReason(jobStatusNow, assignedNode, reportingNode)
		if reportingNode == "" && expectedTenant != "" && tenantID == expectedTenant && assignedNode == "" && (jobStatusNow == "dispatched" || jobStatusNow == "queued") {
			reason = ""
		}
		if reason != "" {
			logProcessingFailureIgnored(logger, fields, reason, errMsg, reportingNode, assignedNode, jobStatusNow)
			return errTxRollbackNoop
		}

		if err := q.MarkProcessingJobFailed(ctx, foghorndb.MarkProcessingJobFailedParams{JobID: jobID, TenantID: tenantID, ErrorMessage: sql.NullString{String: errMsg, Valid: true}}); err != nil {
			return fmt.Errorf("mark job failed: %w", err)
		}

		// Mark the artifact failed (clip AND vod) on the same tx. Without this a failed VOD/clip
		// stays "processing" in the UI forever. The guard only touches a PRE-TERMINAL artifact and is
		// tenant-scoped: a concurrently deleted/expired/aborted/already-ready artifact (or a
		// hash-collision across tenants) must never be resurrected to 'failed'.
		if artHash != "" && (artType == "clip" || artType == "vod") {
			artFailed, err := q.MarkProcessingArtifactFailed(ctx, foghorndb.MarkProcessingArtifactFailedParams{
				ArtifactHash: artHash, ErrorMessage: sql.NullString{String: errMsg, Valid: true}, TenantID: tenantID,
			})
			if err != nil {
				return fmt.Errorf("mark artifact failed for %s: %w", artHash, err)
			}
			// Only emit FAILED if THIS tx actually transitioned the artifact; a 0-row result means it
			// was already terminal (concurrently ready/deleted/expired/aborted) and a false FAILED
			// analytics event must not be emitted. The job-failed transition still commits.
			if artFailed == 0 {
				// nothing to publish
			} else if artType == "clip" {
				// Resolve the stream id when the artifact row lacks it: periscope-ingest drops
				// lifecycle events without a valid stream UUID — how a failed clip stays
				// "processing" in the UI forever.
				if streamID == "" {
					if !streamIDResolved {
						resolvedStreamID = resolveLifecycleStreamID(ctx, streamInternalName)
						streamIDResolved = true
					}
					streamID = resolvedStreamID
				}
				clipData := &ipcpb.ClipLifecycleData{
					Stage:    ipcpb.ClipLifecycleData_STAGE_FAILED,
					ClipHash: artHash,
					Error:    &errMsg,
				}
				if tenantID != "" {
					clipData.TenantId = &tenantID
				}
				if streamID != "" {
					clipData.StreamId = &streamID
				}
				if streamInternalName != "" {
					clipData.StreamInternalName = &streamInternalName
				}
				failed := &publicv1.ClipFailed{
					Artifact: artifactoutbox.ClipArtifact(artHash, streamID),
					Reason:   failureReason,
				}
				if err := artifactoutbox.EnqueueClipTransitionTx(ctx, tx, clipData, failed); err != nil {
					return fmt.Errorf("enqueue clip failure lifecycle for %s: %w", artHash, err)
				}
			} else {
				vodData := &ipcpb.VodLifecycleData{
					Status:  ipcpb.VodLifecycleData_STATUS_FAILED,
					VodHash: artHash,
					Error:   &errMsg,
				}
				if tenantID != "" {
					vodData.TenantId = &tenantID
				}
				failed := &publicv1.UploadFailed{
					Artifact: artifactoutbox.UploadArtifact(artHash),
					Reason:   failureReason,
				}
				if err := artifactoutbox.EnqueueVodTransitionTx(ctx, tx, vodData, failed); err != nil {
					return fmt.Errorf("enqueue vod failure lifecycle for %s: %w", artHash, err)
				}
			}
		}
		return nil
	})
	if txErr != nil {
		if !errors.Is(txErr, errTxRollbackNoop) {
			logger.WithError(txErr).WithFields(fields).Error("Processing job failure did not commit; will retry")
			return fmt.Errorf("commit processing job failure: %w", txErr)
		}
		return nil
	}
	// The API reads artifact status from the Commodore catalog, which only the
	// reconciler writes; without this kick a failed import reads PROCESSING
	// until an unrelated trigger or the slow fallback pass.
	NotifyCatalogDirty()
	logger.WithFields(fields).WithField("error", errMsg).Warn("Processing job failed")
	return nil
}

// processProcessingJobProgress handles periodic progress updates from Helmsman.
// Refreshes updated_at (preventing stale recovery) and emits lifecycle events.
func processProcessingJobProgress(progress *ipcpb.ProcessingJobProgress, nodeID string, logger logging.Logger) {
	if db == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	progressPct := clampProgressPct(progress.GetProgressPct())
	// Chapter jobs deliberately use an attempt-fenced non-UUID identity and do
	// not have a processing_jobs row. Route them before the generic UUID query;
	// PostgreSQL would reject the chapter job ID as invalid UUID rather than
	// returning sql.ErrNoRows, which would otherwise drop the liveness heartbeat.
	if chapterID, attempt, ok := chapterFinalizeIdentityFromJobID(progress.GetJobId()); ok {
		processChapterFinalizeProgress(ctx, chapterID, nodeID, attempt, progressPct, logger)
		return
	}

	// The progress write and its lifecycle sample commit together: a sample exists exactly when the
	// progress it reports was recorded.
	txErr := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		// Update job progress and refresh updated_at so stale recovery doesn't requeue. Bind STRICTLY to the
		// assigned node so a foreign node cannot refresh another node's job (which would defeat stale recovery on a
		// genuinely stuck node). processing_node_id is persisted before the node can report, so an active
		// node-dispatched job always carries it; require an exact match (a NULL assignment is an unbound wildcard).
		q := foghorndb.New(tx)
		var artifactType, streamID, streamInternalName string
		updated, err := q.UpdateProcessingJobProgress(ctx, foghorndb.UpdateProcessingJobProgressParams{
			JobID: progress.GetJobId(), Progress: progressPct, LastMs: progress.GetLastMs(), Waiting: progress.GetWaiting(), SourceDurationMs: progress.GetSourceDurationMs(), ProcessingNodeID: sql.NullString{String: nodeID, Valid: true},
		})
		if errors.Is(err, sql.ErrNoRows) {
			return errTxRollbackNoop
		}
		if err != nil {
			return fmt.Errorf("update processing job progress: %w", err)
		}
		artifactHash, tenantID := updated.ArtifactHash, updated.TenantID
		if updated.Progress.Valid {
			progressPct = clampProgressPct(updated.Progress.Int32)
		}
		// A thumbnail job runs on an already published asset: its progress is the job's lease only,
		// never a processing sample of the asset's lifecycle. An index job is the same.
		if updated.JobType == mist.ProcessingJobTypeThumbnail || updated.JobType == mist.ProcessingJobTypeIndex {
			return nil
		}

		if artifactHash.Valid {
			lifecycle, typeErr := q.GetProcessingArtifactLifecycle(ctx, artifactHash.String)
			if typeErr == nil {
				artifactType, streamID, streamInternalName = lifecycle.ArtifactType, lifecycle.StreamID, lifecycle.StreamInternalName
			}
			if typeErr != nil && !errors.Is(typeErr, sql.ErrNoRows) {
				return fmt.Errorf("look up processing artifact type: %w", typeErr)
			}
		}

		// A URL import's upload completes when its processing node has staged the source, which
		// is also the first point where its size is known.
		if artifactHash.Valid && artifactType == "vod" && tenantID != "" && progress.GetSourceSizeBytes() > 0 {
			staged, stageErr := q.RecordImportSourceStaged(ctx, foghorndb.RecordImportSourceStagedParams{
				ArtifactHash: artifactHash.String, TenantID: tenantID, SizeBytes: progress.GetSourceSizeBytes(),
			})
			if stageErr != nil {
				return fmt.Errorf("record import source staged: %w", stageErr)
			}
			if staged == 1 {
				if enqErr := artifactoutbox.EnqueueArtifactFactTx(ctx, tx, tenantID, &publicv1.UploadCompleted{
					Artifact:  artifactoutbox.UploadArtifact(artifactHash.String),
					SizeBytes: progress.GetSourceSizeBytes(),
				}); enqErr != nil {
					return fmt.Errorf("enqueue upload.completed: %w", enqErr)
				}
			}
		}

		// A progress sample is analytics only, not a domain fact: the artifact's 'processing'
		// transition committed at dispatch. A failed write loses this tick; the next report
		// carries a newer one.
		if artifactHash.Valid {
			var enqErr error
			if artifactType == "clip" {
				clipData := &ipcpb.ClipLifecycleData{
					Stage:           ipcpb.ClipLifecycleData_STAGE_PROGRESS,
					ClipHash:        artifactHash.String,
					ProgressPercent: func() *uint32 { p := uint32(progressPct); return &p }(),
				}
				if tenantID != "" {
					clipData.TenantId = &tenantID
				}
				if streamID != "" {
					clipData.StreamId = &streamID
				}
				if streamInternalName != "" {
					clipData.StreamInternalName = &streamInternalName
				}
				enqErr = artifactoutbox.EnqueueClipLifecycleTx(ctx, tx, clipData)
			} else {
				// DVR chapter finalization has its own path above because chapter jobs are not in
				// foghorn.processing_jobs.
				vodData := &ipcpb.VodLifecycleData{
					Status:      ipcpb.VodLifecycleData_STATUS_PROCESSING,
					VodHash:     artifactHash.String,
					ProgressPct: &progressPct,
				}
				if tenantID != "" {
					vodData.TenantId = &tenantID
				}
				enqErr = artifactoutbox.EnqueueVodLifecycleTx(ctx, tx, vodData)
			}
			if enqErr != nil {
				return fmt.Errorf("enqueue processing progress lifecycle: %w", enqErr)
			}
		}
		return nil
	})
	if errors.Is(txErr, errTxRollbackNoop) {
		logger.WithFields(logging.Fields{"job_id": progress.GetJobId(), "node_id": nodeID}).Debug("Ignored processing progress from a non-owner or terminal job")
	} else if txErr != nil {
		logger.WithError(txErr).WithField("job_id", progress.GetJobId()).Warn("Failed to record processing job progress")
	}
}

func clampProgressPct(progress int32) int32 {
	return max(0, min(progress, 100))
}

func processChapterFinalizeProgress(ctx context.Context, chapterID, nodeID string, expectedAttempt, progressPct int32, logger logging.Logger) {
	// The heartbeat and its lifecycle sample commit together.
	txErr := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		// The node and attempt together own the lease. A report from a foreign node,
		// a replaced attempt, or an attempt-less legacy job matches no row.
		row, err := foghorndb.New(tx).UpdateChapterFinalizeProgress(ctx, foghorndb.UpdateChapterFinalizeProgressParams{
			ChapterID: chapterID, FinalizeNodeID: sql.NullString{String: nodeID, Valid: true}, ExpectedAttempt: expectedAttempt,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return errTxRollbackNoop
		}
		if err != nil {
			return fmt.Errorf("update chapter finalize progress: %w", err)
		}
		artifactHash, tenantID := row.PlaybackArtifactHash.String, row.ATenantID
		vodData := &ipcpb.VodLifecycleData{
			Status: ipcpb.VodLifecycleData_STATUS_PROCESSING, VodHash: artifactHash,
			TenantId: &tenantID, ProgressPct: &progressPct,
		}
		if enqErr := artifactoutbox.EnqueueVodLifecycleTx(ctx, tx, vodData); enqErr != nil {
			return fmt.Errorf("enqueue chapter progress lifecycle: %w", enqErr)
		}
		return nil
	})
	if errors.Is(txErr, errTxRollbackNoop) {
		logger.WithFields(logging.Fields{"chapter_id": chapterID, "node_id": nodeID, "attempt": expectedAttempt}).Debug("Ignored chapter progress from a non-owner or stale attempt")
	} else if txErr != nil {
		logger.WithError(txErr).WithField("chapter_id", chapterID).Warn("Failed to record chapter finalize progress")
	}
}

func SendLocalProcessingJob(nodeID string, req *ipcpb.ProcessingJobRequest) error {
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	// FENCE dispatch to THIS connection generation (same discipline as SendLocalFreezeRequest): hold sendGate
	// across the superseded check AND the Send so a reconnect that retired this connection can't interleave —
	// otherwise a processing job could be delivered to a retired connection and run twice. Fail closed with a
	// non-relayable error on supersede.
	c.sendGate.Lock()
	defer c.sendGate.Unlock()
	if c.superseded.Load() || !connIsCurrentlyRegistered(nodeID, c) {
		return ErrConnSuperseded
	}
	if !c.features().ProcessingTenantEcho {
		return status.Error(codes.FailedPrecondition, "edge sidecar upgrade required for processing result tenant binding")
	}
	if req.GetJobType() == mist.ProcessingJobTypeIndex && !c.features().MediaIndexJobs {
		return status.Error(codes.FailedPrecondition, "edge sidecar upgrade required for index jobs")
	}
	msg := &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_ProcessingJobRequest{ProcessingJobRequest: req},
		SentAt:  timestamppb.Now(),
	}
	return c.stream.Send(msg)
}

// ErrProcessingSlotsFull is returned when a processing job targets a node
// whose processing slots are all taken. Nothing was sent: the job waits for a
// free slot without counting as an attempt.
var ErrProcessingSlotsFull = errors.New("node processing slots are full")

// SendProcessingJob sends a ProcessingJobRequest to the given node, relaying via HA if needed. The job takes one of
// the node's video_transcode slots until the node's next report counts it, so dispatchers that route between two
// reports cannot send a node more jobs than it has free slots. A clip of expiring media takes no slot and is sent to
// a full node too: the node bounds its clips apart from its slots.
func SendProcessingJob(nodeID string, req *ipcpb.ProcessingJobRequest) (err error) {
	sm := state.DefaultManager()
	needsSlot := !mist.ClipSourceExpires(req.GetParams())
	reserved := needsSlot && sm.ReserveProcessingSlot(nodeID, mist.ProcessingClassVideoTranscode)
	if needsSlot && !reserved {
		return ErrProcessingSlotsFull
	}
	defer func() {
		if err != nil && reserved {
			sm.ReleaseProcessingSlot(nodeID, mist.ProcessingClassVideoTranscode)
		}
	}()
	if req.GetJobId() == "" {
		return sendProcessingJob(nodeID, req)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stream := req.GetParams()["source_stream_name"]
	if stream == "" {
		stream = req.GetSourceStreamInternalName()
	}
	legs, err := reserveJobBandwidth(ctx, "processing:"+req.GetJobId(), stream, req.GetParams()["source_node_id"], nodeID)
	if err != nil {
		return err
	}
	if err = sendProcessingJob(nodeID, req); err != nil {
		releasePendingJobBandwidth(legs)
		return err
	}
	activateJobBandwidth(legs)
	return nil
}

func sendProcessingJob(nodeID string, req *ipcpb.ProcessingJobRequest) error {
	err := SendLocalProcessingJob(nodeID, req)
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	relayErr := commandRelay.forward(context.Background(), &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_ProcessingJob{ProcessingJob: req},
	})
	if status.Code(relayErr) == codes.FailedPrecondition {
		return relayErr
	}
	return relayFailure(err, relayErr)
}

// GeneratePresignedGETForArtifact generates a presigned GET URL for an artifact's S3 object.
// The s3URL should be the full S3 URL (s3://bucket/key) stored in foghorn.artifacts.
func GeneratePresignedGETForArtifact(_ context.Context, s3URL string) (string, error) {
	if s3Client == nil {
		return "", fmt.Errorf("s3 client not configured")
	}
	key := s3URL
	if strings.HasPrefix(s3URL, "s3://") {
		// FAIL CLOSED for a FOREIGN bucket: this mints a LOCAL presigned URL, so signing a federation-adopted
		// remote object's s3_url here would hand out a URL against the wrong backend. ParseLocalS3URL errors
		// unless the URL is under this cell's bucket; callers (relay resolve, processing dispatch) then route to
		// federation / revert, never presign a remote object locally. (Cross-provider input is the RFC.)
		parsed, err := s3Client.ParseLocalS3URL(s3URL)
		if err != nil {
			return "", err
		}
		key = parsed
	}
	return s3Client.GeneratePresignedGET(key, 1*time.Hour)
}

// TriggerDtshSync asks a node to upload an index that storage lacks, or that is newer than the stored one.
// indexVersion is the version the node reported, when it reported one. mediaKey is the media object key the
// index was built from, as the caller found it; the attempt is claimed only while it is the asset's media, and
// the node uploads only an index of that media's size and object. Without it nothing is claimed.
func TriggerDtshSync(nodeID, assetHash, assetType, filePath string, indexVersion *int64, mediaKey string) {
	if s3Client == nil || db == nil {
		return
	}

	logger := registry.log.WithFields(logging.Fields{
		"node_id":    nodeID,
		"asset_hash": assetHash,
		"asset_type": assetType,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Resolve the OWNER tenant through the identity facade (the sanctioned hash→tenant authority) so the
	// artifact lookup below is tenant-scoped (repository invariant), rather than reading by hash alone.
	tenantID := ""
	if resolver := identity.Default(); resolver != nil {
		if id, rErr := resolver.ResolveArtifact(ctx, assetHash, assetType); rErr == nil {
			tenantID = strings.TrimSpace(id.TenantID)
		}
	}
	if tenantID == "" {
		logger.Error("Could not resolve tenant for dtsh sync")
		return
	}

	if mediaKey == "" {
		logger.Warn("Skipping .dtsh sync: the index names no media it was built from")
		return
	}
	target, err := foghorndb.New(db).GetArtifactDtshSyncTarget(ctx, foghorndb.GetArtifactDtshSyncTargetParams{ArtifactHash: assetHash, TenantID: tenantID})
	if err != nil {
		logger.WithError(err).Error("Failed to lookup asset for dtsh sync")
		return
	}
	syncObjectKey := target.SyncObjectKey

	expiry := storage.LongestUploadURL
	expirySeconds := int64(expiry.Seconds())
	requestID := fmt.Sprintf("dtsh-%s-%d", assetHash, time.Now().UnixNano())

	req := &ipcpb.DtshSyncRequest{
		RequestId:        requestID,
		AssetType:        assetType,
		AssetHash:        assetHash,
		LocalPath:        filePath,
		UrlExpirySeconds: expirySeconds,
		MediaObjectKey:   mediaKey,
		MediaSizeBytes:   uint64(max(target.SizeBytes, 0)),
	}

	switch assetType {
	case "clip":
		// The .dtsh sidecar's canonical key is derived from the persisted descriptor (sync_object_key +
		// ".dtsh"), never the node path. Like the main object, the presigned PUT targets an attempt-scoped
		// STAGING key — completion HEAD-verifies it and PROMOTES it to the canonical .dtsh key, so the node
		// never holds a canonical .dtsh PUT and cannot overwrite/enlarge the index after verification.
		if !syncObjectKey.Valid || syncObjectKey.String == "" {
			logger.Error("Cannot dispatch clip .dtsh sync: no persisted sync_object_key descriptor")
			return
		}
		presignedURL, err := s3Client.GeneratePresignedPUT(FreezeStagingKey(syncObjectKey.String+".dtsh", requestID), expiry)
		if err != nil {
			logger.WithError(err).Error("Failed to generate presigned URL for clip .dtsh")
			return
		}
		req.PresignedPutUrl = presignedURL
	case "vod":
		// VOD .dtsh, like clip: the presigned PUT targets an attempt-scoped STAGING key derived from the
		// persisted descriptor (sync_object_key + ".dtsh"), never the canonical key or the node filePath —
		// completion HEAD-verifies + promotes it, so the node cannot overwrite/enlarge the index afterward.
		if !syncObjectKey.Valid || syncObjectKey.String == "" {
			logger.Error("Cannot dispatch vod .dtsh sync: no persisted sync_object_key descriptor")
			return
		}
		presignedURL, err := s3Client.GeneratePresignedPUT(FreezeStagingKey(syncObjectKey.String+".dtsh", requestID), expiry)
		if err != nil {
			logger.WithError(err).Error("Failed to generate presigned URL for VOD .dtsh")
			return
		}
		req.PresignedPutUrl = presignedURL
	default:
		// Only clip and vod have a single staged+verified .dtsh index. A recording has none: each chapter
		// is a VOD artifact with its own index. No other type may claim a dtsh attempt or dispatch a
		// request with an empty URL.
		logger.Warn("Skipping .dtsh sync: unsupported asset_type")
		return
	}

	// Record the attempt BEFORE dispatch so the completion (success OR failure) is authenticated
	// against this exact request/node. An unclaimable row (index already synced, a live attempt on
	// another node that isn't yet stale, or a recent failure still within backoff) means we must NOT
	// dispatch a competing upload.
	if claimed, cErr := claimDtshAttempt(ctx, assetHash, requestID, nodeID, tenantID, mediaKey, nullIndexVersion(indexVersion)); cErr != nil || !claimed {
		logger.WithError(cErr).WithField("request_id", requestID).
			Debug("Skipping .dtsh sync: attempt not claimable (already synced or owned by a live attempt)")
		return
	}

	if err := SendDtshSyncRequest(nodeID, req); err != nil {
		logger.WithError(err).Error("Failed to send DtshSyncRequest")
		// Undo the claim (bounded ctx) so the next node report re-triggers. On a settlement failure the row
		// stays dtsh in_progress and the >10min stale re-claim in claimDtshAttempt enqueues its .dtsh staging.
		clearCtx, clearCancel := context.WithTimeout(context.Background(), 10*time.Second)
		clearDtshAttempt(clearCtx, assetHash, requestID, nodeID, tenantID)
		clearCancel()
		return
	}

	logger.Info("Sent DtshSyncRequest for incremental .dtsh sync")
}

// Default storage base path when node has no StorageLocal configured.
// Matches HELMSMAN_STORAGE_LOCAL_PATH's native default for consistent path
// reconstruction (containers use /data/storage but always report
// StorageLocal). Override with FOGHORN_DEFAULT_STORAGE_BASE for fleets on a
// legacy layout.
var defaultStorageBase = "/var/lib/frameworks/edge-storage"

// SetDefaultStorageBase overrides the default storage base path (FOGHORN_DEFAULT_STORAGE_BASE).
func SetDefaultStorageBase(path string) {
	if path != "" {
		defaultStorageBase = path
	}
}

func storageBasePathForNode(nodeID string) string {
	if nodeID != "" {
		if ns := state.DefaultManager().GetNodeState(nodeID); ns != nil && ns.StorageLocal != "" {
			return ns.StorageLocal
		}
	}
	return defaultStorageBase
}

// artifactRepo provides database access for dual-storage sync tracking.
var artifactRepo state.ArtifactRepository

// SetArtifactRepository sets the artifact repository for sync tracking.
func SetArtifactRepository(repo state.ArtifactRepository) {
	artifactRepo = repo
}

// DeleteNodeArtifact removes a node's local-copy row and emits a LOST placement in
// one transaction (via the repository), so explicit deletion/eviction updates the
// analytics projection.
func DeleteNodeArtifact(ctx context.Context, artifactHash, nodeID string, nodeClockDeletedAtMs int64) (state.NodeArtifactDeletionOutcome, error) {
	if artifactRepo == nil {
		return state.NodeArtifactDeletionParentMissing, nil
	}
	return artifactRepo.DeleteNodeArtifact(ctx, artifactHash, nodeID, nodeClockDeletedAtMs)
}

// handleNodeArtifactDeleted applies a node's report that it removed an artifact's local bytes. del.NodeId
// is the authenticated session's node, set by the caller, so a node only ever retires its own placement.
// The database removes the placement and emits LOST atomically unless a newer node-clock inventory
// snapshot proves the same node has already reacquired the copy. The returned error reports that the
// placement removal did not commit, so the node's report must be delivered again.
func handleNodeArtifactDeleted(ctx context.Context, del *ipcpb.ArtifactDeleted) error {
	logger := controlLogger()
	artifactHash := del.GetArtifactHash()
	nodeID := del.GetNodeId()
	reason := del.GetReason()

	outcome, err := DeleteNodeArtifact(ctx, artifactHash, nodeID, del.GetDeletedAtMs())
	if err != nil {
		ObserveArtifactDeletionOutcome("error")
		logger.WithError(err).WithField("artifact_hash", artifactHash).Error("Failed to remove artifact node assignment")
		return fmt.Errorf("remove artifact node assignment: %w", err)
	}
	ObserveArtifactDeletionOutcome(string(outcome))
	if outcome != state.NodeArtifactDeletionApplied {
		logger.WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"node_id":       nodeID,
			"outcome":       outcome,
		}).Info("Artifact deletion did not remove a placement")
		return nil
	}
	if stateErr := state.DefaultManager().ApplyArtifactDeleted(ctx, artifactHash, nodeID); stateErr != nil {
		logger.WithError(stateErr).WithField("artifact_hash", artifactHash).Warn("Failed to apply artifact deletion to stream state")
	}
	if db == nil {
		return nil
	}

	// A synced artifact with no remaining node copy is now S3-only.
	hasAnyNodes, nodeErr := foghorndb.New(db).ArtifactHasActiveNodes(ctx, artifactHash)
	if nodeErr != nil {
		logger.WithError(nodeErr).WithField("artifact_hash", artifactHash).Warn("Failed to check remaining artifact nodes")
	} else if !hasAnyNodes {
		if markErr := foghorndb.New(db).MarkArtifactS3OnlyWhenUnhosted(ctx, artifactHash); markErr != nil {
			logger.WithError(markErr).WithField("artifact_hash", artifactHash).Warn("Failed to mark artifact as S3-only")
		}
	}

	logger.WithFields(logging.Fields{
		"artifact_hash": artifactHash,
		"node_id":       nodeID,
		"reason":        reason,
	}).Info("Artifact removed from node")
	return nil
}

// ReconcileNodeCopies seeds never-emitted present copies and sweeps stale-present rows
// so the analytics projection is seeded on boot and heals non-emitting writes. No-op if
// the repository is unset. Returns the number of copies emitted.
func ReconcileNodeCopies(ctx context.Context) (int, error) {
	if artifactRepo == nil {
		return 0, nil
	}
	return artifactRepo.ReconcileNodeCopies(ctx)
}

// RefreshNodeCopy synchronously emits GAINED for a present copy whose analytics
// projection is absent — called by writers that restore/create presence outside the
// emitting paths so the transition lands immediately. No-op if the repository is unset.
func RefreshNodeCopy(ctx context.Context, artifactHash, nodeID string) error {
	if artifactRepo == nil {
		return nil
	}
	return artifactRepo.RefreshNodeCopy(ctx, artifactHash, nodeID)
}

// RegisterDVRRecordingOrigin registers the DVR recording node as origin (with base_url)
// through the atomic transition path. No-op if the repository is unset.
func RegisterDVRRecordingOrigin(ctx context.Context, artifactHash, nodeID, baseURL string) error {
	if artifactRepo == nil {
		return nil
	}
	return artifactRepo.RegisterDVRRecordingOrigin(ctx, artifactHash, nodeID, baseURL)
}

// GetRelayBaseURL returns the URL Mist on the given node uses to reach
// Helmsman's /internal/artifact/* relay. Captured at Register time from the
// node's HELMSMAN_RELAY_BASE_URL env var. Returns "" when the node has not
// connected or did not advertise a relay URL — callers must treat this as
// "cannot route through relay, abort STREAM_SOURCE" rather than fabricating
// 127.0.0.1, which is wrong wherever Mist and Helmsman do not share loopback.
func GetRelayBaseURL(nodeID string) string {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	c, ok := registry.conns[nodeID]
	if !ok || c == nil {
		return ""
	}
	return c.relayBaseURL
}

// processCanDeleteRequest handles can-delete checks from Helmsman. Before
// deleting a local asset copy, Helmsman asks Foghorn if it's safe.
func processCanDeleteRequest(req *ipcpb.CanDeleteRequest, nodeID string, stream ipcpb.HelmsmanControl_ConnectServer, logger logging.Logger) {
	assetHash := req.GetAssetHash()
	requestingNodeID := req.GetNodeId()
	if requestingNodeID == "" {
		requestingNodeID = nodeID
	}

	logger.WithFields(logging.Fields{
		"asset_hash": assetHash,
		"node_id":    requestingNodeID,
	}).Info("Processing can-delete request")

	response := &ipcpb.CanDeleteResponse{
		AssetHash:    assetHash,
		SafeToDelete: false,
		Reason:       "unknown",
	}

	if artifactRepo == nil {
		logger.Warn("Artifact repository not configured, rejecting delete")
		response.Reason = "not_configured"
		sendCanDeleteResponse(stream, response, logger)
		return
	}

	ctx := context.Background()
	info, err := artifactRepo.GetArtifactSyncInfo(ctx, assetHash)
	if err != nil {
		logger.WithError(err).WithField("asset_hash", assetHash).Error("Failed to get sync status")
		response.Reason = "db_error"
		sendCanDeleteResponse(stream, response, logger)
		return
	}

	terminal := info != nil && (info.LifecycleStatus == "deleted" || info.LifecycleStatus == "expired" || info.LifecycleStatus == "aborted")
	durable, durableReason := false, ""
	if !terminal {
		// The node whose copy goes is the authenticated connection's.
		copyNode := nodeID
		if copyNode == "" {
			copyNode = requestingNodeID
		}
		durable, durableReason = verifyDurableArtifactCopy(ctx, info, copyNode, logger)
	}
	if terminal {
		response.SafeToDelete = true
		response.Reason = "catalog_terminal"
		logger.WithFields(logging.Fields{
			"asset_hash": assetHash,
			"status":     info.LifecycleStatus,
		}).Info("Terminal catalog artifact is safe to remove locally")
	} else if durable {
		response.SafeToDelete = true
		response.Reason = durableReason

		// Calculate warm duration (how long asset was cached before eviction)
		cachedAt, err := artifactRepo.GetCachedAt(ctx, assetHash)
		if err == nil && cachedAt > 0 {
			warmDurationMs := time.Now().UnixMilli() - cachedAt
			response.WarmDurationMs = warmDurationMs
			logger.WithFields(logging.Fields{
				"asset_hash":       assetHash,
				"warm_duration_ms": warmDurationMs,
			}).Info("Asset durable copy verified, safe to delete local copy")
		} else {
			logger.WithField("asset_hash", assetHash).Info("Asset durable copy verified, safe to delete local copy (no cached_at)")
		}
	} else {
		// No local durability proof. A remote storage/origin cluster attribution is NOT durability proof:
		// storage_cluster_id/origin_cluster_id only record WHERE the bytes would live, not that a durable
		// object exists — a pending/failed artifact carries a cluster id but no synced object. Fail CLOSED
		// (SafeToDelete stays false) and report the real sync state.

		// Check if sync is in progress
		if info == nil {
			response.Reason = "not_found"
		} else if info.SyncStatus == "in_progress" {
			response.Reason = "sync_pending"
		} else if info.SyncStatus == "failed" {
			response.Reason = "sync_failed"
		} else if info.SyncStatus == "synced" {
			response.Reason = durableReason
		} else {
			response.Reason = "not_synced"
		}
		logger.WithFields(logging.Fields{
			"asset_hash": assetHash,
			"reason":     response.Reason,
		}).Info("Asset not safe to delete")
	}

	sendCanDeleteResponse(stream, response, logger)
}

func verifyDurableArtifactCopy(ctx context.Context, info *state.ArtifactSyncInfo, nodeID string, logger logging.Logger) (bool, string) {
	if info == nil {
		return false, "not_found"
	}
	if info.SyncStatus != "synced" {
		return false, "not_synced"
	}
	if info.S3URL == "" {
		return false, "synced_missing_s3_url"
	}
	if s3Client == nil {
		return false, "s3_not_configured"
	}
	key, err := s3Client.ParseS3URL(info.S3URL)
	if err != nil || key == "" {
		if logger != nil && err != nil {
			logger.WithError(err).WithField("asset_hash", info.ArtifactHash).Warn("Failed to parse synced artifact S3 URL")
		}
		return false, "s3_url_invalid"
	}
	if info.ArtifactType == "dvr" {
		return verifyDurableDVRCopy(ctx, info, key, nodeID, logger)
	}
	keys, err := s3Client.ListPrefix(ctx, key)
	if err != nil {
		if logger != nil {
			logger.WithError(err).WithFields(logging.Fields{
				"asset_hash": info.ArtifactHash,
				"s3_key":     key,
			}).Warn("Failed to verify synced artifact in S3")
		}
		return false, "s3_verify_failed"
	}
	for _, got := range keys {
		if got == key {
			return true, "synced_verified"
		}
	}
	if logger != nil {
		logger.WithFields(logging.Fields{
			"asset_hash": info.ArtifactHash,
			"s3_key":     key,
		}).Warn("Artifact marked synced but durable object is missing")
	}
	return false, "s3_object_missing"
}

// verifyDurableDVRCopy proves a DVR recording durable. A DVR's s3_url is the
// recording's key prefix, not one object: its durable copy is the segment
// objects under <prefix>/segments/, the object of each ledger segment in
// uploaded or deleted_local state. Segments reclaimed after their chapters
// froze leave both the ledger's stored set and S3, so a fully reclaimed
// recording needs no objects; the chapter VOD artifacts own its content then.
func verifyDurableDVRCopy(ctx context.Context, info *state.ArtifactSyncInfo, prefix, nodeID string, logger logging.Logger) (bool, string) {
	stored, err := listStoredDVRSegmentKeys(ctx, info.ArtifactHash)
	if err != nil {
		if logger != nil {
			logger.WithError(err).WithField("asset_hash", info.ArtifactHash).Warn("Failed to read DVR segment ledger for durability check")
		}
		return false, "s3_verify_failed"
	}
	// A recording settles as synced once any segment is stored, while its node
	// can still hold segments whose upload never finished (pending, or presumed
	// lost with upload_unfinished and still awaited). The node's recording
	// directory is the only copy of those, so it is not durable while the node,
	// or a row recorded before segments carried their node, holds one.
	holders, err := ListAwaitedDVRSegmentHolders(ctx, info.ArtifactHash)
	if err != nil {
		if logger != nil {
			logger.WithError(err).WithField("asset_hash", info.ArtifactHash).Warn("Failed to read DVR segments awaiting upload for durability check")
		}
		return false, "s3_verify_failed"
	}
	for _, holder := range holders {
		if holder == "" || holder == nodeID {
			return false, "dvr_segments_awaiting_upload"
		}
	}
	segmentPrefix := strings.TrimSuffix(prefix, "/") + "/segments/"
	keys, err := s3Client.ListPrefix(ctx, segmentPrefix)
	if err != nil {
		if logger != nil {
			logger.WithError(err).WithFields(logging.Fields{
				"asset_hash": info.ArtifactHash,
				"s3_prefix":  segmentPrefix,
			}).Warn("Failed to verify synced DVR segments in S3")
		}
		return false, "s3_verify_failed"
	}
	missing, err := missingDVRSegmentObjects(ctx, stored, keys)
	if err != nil {
		if logger != nil {
			logger.WithError(err).WithField("asset_hash", info.ArtifactHash).Warn("Failed to match DVR segment ledger against S3")
		}
		return false, "s3_verify_failed"
	}
	if len(missing) == 0 {
		return true, "synced_verified"
	}
	if logger != nil {
		logger.WithFields(logging.Fields{
			"asset_hash":        info.ArtifactHash,
			"s3_prefix":         segmentPrefix,
			"uploaded_segments": len(stored),
			"s3_segments":       len(keys),
			"missing_segments":  len(missing),
			"first_missing_key": missing[0],
		}).Warn("DVR marked synced but its uploaded segments are missing from S3")
	}
	return false, "s3_object_missing"
}

// dvrDurableHeadMax bounds the stored segments outside the recording's
// listing that one durability check looks up one by one.
const dvrDurableHeadMax = 64

// listStoredDVRSegmentKeys returns the object keys of the recording's segments
// the ledger records as stored.
func listStoredDVRSegmentKeys(ctx context.Context, dvrHash string) ([]string, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	return foghorndb.New(db).ListStoredDVRSegmentKeys(ctx, dvrHash)
}

// missingDVRSegmentObjects returns the stored keys S3 does not hold. listed is
// the listing of the recording's segment prefix; a stored key outside it is
// looked up on its own. The ledger is matched key by key, so another object
// under the prefix, such as a stale upload, never stands in for a missing one.
func missingDVRSegmentObjects(ctx context.Context, stored, listed []string) ([]string, error) {
	present := make(map[string]struct{}, len(listed))
	for _, key := range listed {
		present[key] = struct{}{}
	}
	var missing []string
	looked := 0
	for _, key := range stored {
		if _, ok := present[key]; ok {
			continue
		}
		if key == "" || looked >= dvrDurableHeadMax {
			missing = append(missing, key)
			continue
		}
		looked++
		exists, err := s3Client.Exists(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("look up dvr segment object %s: %w", key, err)
		}
		if !exists {
			missing = append(missing, key)
		}
	}
	return missing, nil
}

// sendCanDeleteResponse sends a CanDeleteResponse back to Helmsman
// maxHeldClipCuts is the most cuts one request may name.
const maxHeldClipCuts = 1000

// processHeldClipCutsRequest answers which jobs of the clip cuts a node keeps
// have ended: they neither run nor wait to run. Nothing is answered when the
// jobs cannot be read, so the node keeps its cuts.
func processHeldClipCutsRequest(req *ipcpb.HeldClipCutsRequest, stream ipcpb.HelmsmanControl_ConnectServer, logger logging.Logger) {
	if db == nil || len(req.GetCuts()) > maxHeldClipCuts {
		return
	}
	var jobIDs, tenantIDs []string
	valid := make([]*ipcpb.HeldClipCut, 0, len(req.GetCuts()))
	for _, cut := range req.GetCuts() {
		if uuid.Validate(cut.GetJobId()) != nil || uuid.Validate(cut.GetTenantId()) != nil {
			continue
		}
		valid = append(valid, cut)
		jobIDs = append(jobIDs, cut.GetJobId())
		tenantIDs = append(tenantIDs, cut.GetTenantId())
	}
	response := &ipcpb.HeldClipCutsResponse{RequestId: req.GetRequestId()}
	if len(valid) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		rows, err := foghorndb.New(db).ListActiveProcessingJobs(ctx, foghorndb.ListActiveProcessingJobsParams{JobIds: jobIDs, TenantIds: tenantIDs})
		if err != nil {
			logger.WithError(err).Warn("Jobs of held clip cuts could not be read")
			return
		}
		active := make(map[string]bool, len(rows))
		for _, row := range rows {
			active[row.JobID+"/"+row.TenantID] = true
		}
		for _, cut := range valid {
			if !active[strings.ToLower(cut.GetJobId()+"/"+cut.GetTenantId())] {
				response.EndedJobIds = append(response.EndedJobIds, cut.GetJobId())
			}
		}
	}
	msg := &ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_HeldClipCutsResponse{HeldClipCutsResponse: response}}
	if err := stream.Send(msg); err != nil {
		logger.WithError(err).Warn("Failed to answer a held clip cuts request")
	}
}

func sendCanDeleteResponse(stream ipcpb.HelmsmanControl_ConnectServer, response *ipcpb.CanDeleteResponse, logger logging.Logger) {
	msg := &ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_CanDeleteResponse{CanDeleteResponse: response},
	}

	if err := stream.Send(msg); err != nil {
		logger.WithFields(logging.Fields{
			"asset_hash": response.AssetHash,
			"error":      err,
		}).Error("Failed to send can-delete response")
	}
}

// processSyncComplete handles sync completion from Helmsman
// After Helmsman uploads an asset to S3 (without deleting local), it notifies Foghorn
func processSyncComplete(complete *ipcpb.SyncComplete, nodeID string, logger logging.Logger) error {
	return processSyncCompleteAt(complete, nodeID, 0, logger)
}

// processSyncCompleteAt retains a durable completion on transient verification,
// publication or commit failure. Attempt fences make its replay safe after reconnect.
func processSyncCompleteAt(complete *ipcpb.SyncComplete, nodeID string, nodeClockCompletedAtMs int64, logger logging.Logger) (commitErr error) {
	requestID := complete.GetRequestId()
	assetHash := complete.GetAssetHash()
	status := complete.GetStatus()
	// s3_url is never trusted from the node — the canonical URL is derived server-side from the persisted
	// descriptor below, so this starts empty. The reporting node is the authenticated connection (the
	// payload no longer carries a node_id), so a node can never attribute this sync to a different node.
	s3URL := ""
	sizeBytes := complete.GetSizeBytes()
	errorMsg := complete.GetError()
	reportingNodeID := nodeID

	logger.WithFields(logging.Fields{
		"request_id": requestID,
		"asset_hash": assetHash,
		"status":     status,
		"s3_url":     s3URL,
		"size_bytes": sizeBytes,
		"error":      errorMsg,
		"node_id":    reportingNodeID,
	}).Info("Sync operation completed")

	if artifactRepo == nil {
		logger.Warn("Artifact repository not configured, cannot update sync status")
		return fmt.Errorf("sync completion repository unavailable")
	}

	// Bounded: the completion does S3 HEAD + a promote (server-side copy) and a short DB transaction. An
	// unbounded context would let a stalled S3 call hold the transaction open indefinitely.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	dtshIncluded := complete.GetDtshIncluded()

	// Resolve the artifact OWNER tenant through the identity facade (the sanctioned hash→tenant authority)
	// so EVERY completion query below is tenant-scoped, per the repository invariant. A completion that
	// cannot be attributed to an owner tenant is refused (the tenant-scoped guards match zero rows).
	resolver := identity.Default()
	if resolver == nil {
		return fmt.Errorf("resolve sync completion owner: identity service unavailable")
	}
	owner, ownerErr := resolver.ResolveArtifact(ctx, assetHash, "")
	if ownerErr != nil {
		if errors.Is(ownerErr, identity.ErrUnknown) && !errors.Is(ownerErr, identity.ErrUnavailable) {
			return nil
		}
		return fmt.Errorf("resolve sync completion owner: %w", ownerErr)
	}
	ownerTenant := strings.TrimSpace(owner.TenantID)
	if ownerTenant == "" {
		return fmt.Errorf("resolve sync completion owner: missing tenant")
	}

	// A completion that arrives after its artifact was deleted ends here, before any object-storage work: the
	// deletion removed the published objects, and the attempt's staged objects are collected from the publication
	// ledger by the deletion's cleanup. A failed status read falls through to the guarded transitions below, which
	// refuse a deleted artifact on their own.
	if deleted, deletedStatus := syncCompletionArtifactDeleted(ctx, assetHash, ownerTenant); deleted {
		incArtifactSyncOutcome("artifact_deleted")
		logger.WithFields(logging.Fields{
			"request_id":      requestID,
			"asset_hash":      assetHash,
			"status":          status,
			"artifact_status": deletedStatus,
			"node_id":         reportingNodeID,
		}).Info("Sync completion for an artifact that was deleted meanwhile; nothing is published")
		return
	}

	switch status {
	case "success":
		incArtifactSyncOutcome("success")
		var artifactType, internalName, format, tenantID, streamID, syncObjectKey, syncStatusRow, previousActiveKey, previousActiveDtshKey, previousS3URL, previousDtshReq, previousVodKey string
		var dtshAttemptMediaKey, currentMediaKey string
		// The identity read is TENANT-SCOPED (ownerTenant, resolved via the identity facade) AND scoped to the
		// SERVER-ASSIGNED attempt for THIS node: the row matches only when the owner tenant ($2) matches AND
		// the echoed request id ($3, = FreezePermissionResponse.attempt_id) + authenticated connection ($4)
		// equal the persisted MAIN or DTSH attempt identity. This satisfies the tenant-scoping invariant and
		// yields tenantID="" (→ downstream no-op) for a stale / duplicate / wrong-node / wrong-tenant
		// completion. A genuine read error refuses (fail closed).
		if db != nil {
			attempt, idErr := foghorndb.New(db).GetSyncCompletionAttempt(ctx, foghorndb.GetSyncCompletionAttemptParams{
				ArtifactHash: assetHash, TenantID: ownerTenant, SyncRequestID: sql.NullString{String: requestID, Valid: true}, SyncNodeID: sql.NullString{String: reportingNodeID, Valid: true},
			})
			if idErr == nil {
				artifactType, internalName, format, tenantID, streamID = attempt.ArtifactType, attempt.StreamInternalName, attempt.Format, attempt.TenantID, attempt.StreamID
				syncObjectKey, syncStatusRow, previousActiveKey, previousActiveDtshKey, previousS3URL, previousDtshReq = attempt.SyncObjectKey, attempt.SyncStatus, attempt.ActiveObjectKey, attempt.ActiveDtshKey, attempt.S3Url, attempt.DtshSyncRequestID
				previousVodKey = attempt.VodKey
				dtshAttemptMediaKey, currentMediaKey = attempt.DtshSyncMediaKey, attempt.MediaKey
			} else if !errors.Is(idErr, sql.ErrNoRows) {
				logger.WithError(idErr).WithField("asset_hash", assetHash).Error("sync completion: attempt-scoped identity pre-read failed; refusing to apply")
				return fmt.Errorf("read sync completion attempt: %w", idErr)
			}
		}
		if tenantID == "" {
			return nil
		}
		// LEGACY ROWS (synced before version-addressing) carry no active_object_key/active_dtsh_key: the durable
		// object lives at the key encoded in s3_url and any .dtsh co-located at <media>.dtsh. A non-empty s3_url on
		// a clip/vod means a prior durable object exists — recover its key (prefix-aware, via the live client) so a
		// re-publish SUPERSEDES and enqueues it (rather than orphaning it) and an incremental .dtsh has a media key
		// to gate/co-locate under. This is gated on s3_url, NOT sync_status: a re-upload resets the row to
		// in_progress, so the exact leak (re-uploaded legacy VOD's old object) surfaces with sync_status
		// 'in_progress'. A first freeze has an empty s3_url, so this never fabricates a bogus predecessor. The
		// postdeploy backfill fills active_object_key from vod_metadata for the common case; this closes the rest.
		if previousActiveKey == "" && previousS3URL != "" && (artifactType == "clip" || artifactType == "vod") && s3Client != nil {
			if k, perr := s3Client.ParseS3URL(previousS3URL); perr == nil && k != "" {
				previousActiveKey = k
				if previousActiveDtshKey == "" {
					previousActiveDtshKey = k + ".dtsh"
				}
			}
		}
		// Older VOD rows can have only the tenant-scoped metadata pointer. A
		// replacement overwrites it, so retain that predecessor for the same
		// in-transaction cleanup and kept-original check used by other uploads.
		if previousActiveKey == "" && artifactType == "vod" {
			prefix := "vod/" + tenantID + "/" + assetHash + "/"
			if file, ok := strings.CutPrefix(previousVodKey, prefix); ok && file != "" && !strings.ContainsAny(file, "/\\") {
				previousActiveKey = previousVodKey
				if previousActiveDtshKey == "" {
					previousActiveDtshKey = previousVodKey + ".dtsh"
				}
			}
		}
		// A clip/vod in_progress attempt always carries the sync_object_key bound at claim time. Refuse a
		// descriptor-less clip/vod completion rather than promote an unverified reconstructed key: the row
		// stays in_progress for stale recovery to requeue with a bound descriptor.
		if (artifactType == "clip" || artifactType == "vod") && syncObjectKey == "" {
			logger.WithField("asset_hash", assetHash).Warn("Refusing descriptor-less clip/vod sync completion; row left for stale recovery to requeue with a bound descriptor")
			return
		}
		// An incremental index describes the media its attempt was claimed for. Media replaced since
		// then (a restore, or a chapter finalized and frozen again) makes it the previous version's:
		// the attempt fails, nothing is published, and the new media's index is claimed afresh.
		if dtshIncluded && syncStatusRow == "synced" && previousDtshReq == requestID && (dtshAttemptMediaKey == "" || dtshAttemptMediaKey != currentMediaKey) {
			logger.WithFields(logging.Fields{"asset_hash": assetHash, "node_id": reportingNodeID, "attempt_media_key": dtshAttemptMediaKey, "media_key": currentMediaKey}).
				Warn("Refusing an uploaded index: it was built from media that is no longer the asset's")
			applyDtshCompletionFailure(ctx, assetHash, reportingNodeID, requestID, "index built from replaced media", tenantID, logger)
			return nil
		}
		// SERVER-SIDE VERIFICATION + PUBLICATION, performed OUTSIDE the database transaction. A node's
		// "success" and reported size_bytes are SELF-ATTESTED. The node holds part URLs for an upload to the
		// FRESH, IMMUTABLE candidate key FreezePublishKey(sync_object_key, attempt), which is not a served object
		// and does not exist until Foghorn checks every part and completes the upload; the part URLs are useless
		// afterwards. The .dtsh index is small and still goes through a staging key and a conditional copy. The
		// transaction then only FLIPS the active pointers to the verified objects. If the CAS is lost or the
		// commit fails, they are unreferenced orphans (enqueued for durable cleanup). Missing or wrong parts FAIL
		// CLOSED; a transient error is RETRYABLE. Only clip/vod carry a single object.
		dtshStagingToCleanup := "" // .dtsh staging; enqueued for durable cleanup at commit
		publishMainKey := ""       // the fresh candidate the main object was PUBLISHED to (empty ⇒ dtsh-only / DVR)
		publishDtshKey := ""       // the fresh, attempt-versioned key the .dtsh index was PUBLISHED to
		if s3Client != nil && syncObjectKey != "" && (artifactType == "clip" || artifactType == "vod") {
			if syncStatusRow == "in_progress" {
				candidate := FreezePublishKey(syncObjectKey, requestID)
				upload, uErr := loadMultipartFreeze(ctx, db, candidate, requestID, tenantID)
				if uErr != nil {
					return fmt.Errorf("read multipart freeze: %w", uErr)
				}
				if upload.id == "" {
					logger.WithFields(logging.Fields{"asset_hash": assetHash, "candidate_key": candidate}).
						Warn("Refusing sync completion: the attempt has no multipart upload; leaving attempt for stale recovery")
					return nil
				}
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), freezePublicationTimeout(upload.size))
				defer cancel()
				// A failure leaves the attempt in_progress and its candidate unqueued: a retry finishes the SAME
				// upload, and stale recovery collects an attempt that nothing retries.
				if mErr := finishMultipartFreeze(ctx, s3Client, candidate, upload); errors.Is(mErr, errMultipartFreezeInvalid) {
					logger.WithError(mErr).WithFields(logging.Fields{"asset_hash": assetHash, "candidate_key": candidate}).
						Warn("Refusing sync completion: the uploaded parts do not match the freeze; leaving attempt for stale recovery")
					return nil
				} else if mErr != nil {
					logger.WithError(mErr).WithFields(logging.Fields{"asset_hash": assetHash, "candidate_key": candidate}).
						Warn("Sync completion could not finish the multipart upload; leaving attempt in_progress for retry")
					return fmt.Errorf("finish multipart freeze: %w", mErr)
				}
				// The checked size is authoritative for durable state AND billing.
				publishMainKey, sizeBytes = candidate, uint64(upload.size)
			}
			// The .dtsh index CO-LOCATES with the current media object version (readers derive it as
			// <active_object_key>.dtsh). Publish the verified staged .dtsh to <mediaKey>.dtsh, where mediaKey is
			// the just-published main object (bundled) or the row's CURRENT active object (incremental .dtsh on
			// an already-synced row). If nothing verifiable is staged, downgrade (the incremental .dtsh retries).
			if dtshIncluded {
				mediaKey := publishMainKey
				if mediaKey == "" {
					mediaKey = previousActiveKey
				}
				stagingKey := FreezeStagingKey(syncObjectKey+".dtsh", requestID)
				dExists, dSize, dEtag, dErr := s3Client.HeadObjectInfo(ctx, stagingKey)
				if dErr != nil {
					logger.WithError(dErr).WithFields(logging.Fields{"asset_hash": assetHash, "staging_key": stagingKey}).
						Warn("Sync completion .dtsh staging HEAD failed (transient); leaving attempt in_progress for retry")
					return fmt.Errorf("verify staged index: %w", dErr)
				}
				if dExists {
					// The node UPLOADED a .dtsh staging object. Schedule it for cleanup NOW — regardless of whether
					// we finalize — so a downgrade (invalid/zero-byte size, a ledger-write failure, or a failed
					// promote) on a committing MAIN completion cannot leak it: the success tx enqueues
					// dtshStagingToCleanup. (On the incremental dtsh-only path a downgrade returns without a commit;
					// there the >10min stale-.dtsh re-claim collects this staging object.)
					dtshStagingToCleanup = stagingKey
				}
				refusal := ""
				if mediaKey != "" && dExists && dSize > 0 && strings.TrimSpace(dEtag) != "" && publishMainKey == "" {
					// An index uploaded for media already published must describe it. A bundled upload's
					// media is the node's own copy, which the catalog duration may not describe yet.
					var cErr error
					if refusal, cErr = checkStagedIndex(ctx, assetHash, tenantID, stagingKey); cErr != nil {
						refusal = "uploaded index could not be read: " + cErr.Error()
					}
				}
				if refusal != "" {
					logger.WithFields(logging.Fields{"asset_hash": assetHash, "staging_key": stagingKey, "node_id": reportingNodeID, "reason": refusal}).
						Warn("Not finalizing dtsh_synced: the uploaded index does not describe the stored media")
					dtshIncluded = false
				} else if mediaKey == "" || !dExists || dSize <= 0 || strings.TrimSpace(dEtag) == "" {
					logger.WithFields(logging.Fields{"asset_hash": assetHash, "staging_key": stagingKey}).
						Warn("Not finalizing dtsh_synced: no verifiable staged .dtsh index (or no media object to co-locate under)")
					dtshIncluded = false
				} else {
					// mediaKey still GATES finalization (there must be a media object), but the .dtsh KEY is now
					// version-addressed by the attempt (not co-located at a fixed <media>.dtsh).
					dcand := FreezePublishDtshKey(syncObjectKey, requestID)
					// Record the .dtsh staging + candidate ledger rows (idempotent). For a BUNDLED attempt these
					// re-assert rows already written at claim time (RecordFreezePublicationLedgerTx); for an
					// INCREMENTAL .dtsh-only attempt (claimDtshAttempt, which does NOT write the ledger at claim
					// time) this insertion IS the durability source for the .dtsh candidate. Either way, if it fails
					// we must NOT finalize dtsh_synced: without a durable ledger row a completion lost to a
					// concurrent duplicate could leak the promoted candidate — so downgrade and let the retry re-run.
					if lErr := RecordPublicationPairDB(ctx, db, assetHash, tenantID, requestID, stagingKey, dcand); lErr != nil {
						logger.WithError(lErr).WithField("asset_hash", assetHash).Warn("Sync completion: failed to record .dtsh publication ledger; not finalizing dtsh_synced")
						dtshIncluded = false
					} else if _, pErr := s3Client.PromoteObject(ctx, stagingKey, dcand, dEtag); pErr != nil {
						// Downgrade (retryable). The ledger row (recorded above) lets the sweep collect the candidate;
						// dtshStagingToCleanup (set above) enqueues the staging on a committing main completion.
						logger.WithError(pErr).WithFields(logging.Fields{"asset_hash": assetHash, "staging_key": stagingKey}).
							Warn("Not finalizing dtsh_synced: .dtsh publication failed (overwrite race or transient)")
						dtshIncluded = false
					} else {
						publishDtshKey = dcand
					}
				}
			}
		}

		// The canonical S3 URL is ALWAYS derived SERVER-SIDE (s3URL starts empty above), from the object we
		// just PUBLISHED (the fresh candidate) for a main upload; for the dtsh-only path (media unchanged) the
		// row keeps its current s3_url (the guarded UPDATE's COALESCE preserves it since applied==0). DVR is a
		// prefix. A synced main upload MUST carry a usable URL — fail closed if S3 is unavailable.
		if s3Client != nil {
			switch {
			case publishMainKey != "":
				s3URL = s3Client.BuildS3URL(publishMainKey)
			case syncStatusRow == "synced" && previousActiveKey != "":
				s3URL = s3Client.BuildS3URL(previousActiveKey)
			case artifactType == "dvr" && tenantID != "" && internalName != "":
				s3Prefix := s3Client.BuildDVRS3Key(tenantID, internalName, assetHash)
				s3URL = s3Client.BuildS3URL(s3Prefix)
			case syncObjectKey != "":
				s3URL = s3Client.BuildS3URL(syncObjectKey)
			}
		}
		if s3URL == "" {
			logger.WithField("asset_hash", assetHash).Warn("Refusing sync completion: could not derive a usable canonical S3 URL (S3 unavailable/misconfigured); retaining completion for retry")
			return fmt.Errorf("sync completion storage unavailable")
		}

		if db == nil {
			return
		}

		// This completion is bound by the EXACT (attempt id + node) match on the outstanding attempt, enforced
		// by the guarded UPDATE below. The attempt id is SERVER-MINTED (issued at permission time, echoed by
		// the node), and the node is the authenticated connection — so a node can only complete an operation
		// Foghorn assigned. The artifact-owner tenant scopes the mutation as PARTITION SCOPING (sourced from
		// the attempt-scoped read above). When no main-upload attempt matches, the UPDATE affects zero rows
		// and the code falls through to the incremental .dtsh path below.
		guardTenant := tenantID

		// Provider copies have their own size budget; database work remains bounded independently.
		cancel()
		ctx, cancel = context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		// Read-only work BEFORE the guarded transaction: the chapter this artifact finalized (if any)
		// and the canonical VOD S3 key to persist. Doing the lookups here keeps the transaction short.
		chapterID := ""
		if dtshIncluded {
			chapterID = chapterOriginIDForArtifact(ctx, assetHash)
		}
		// vod_metadata.s3_key must equal the PUBLISHED object key (active_object_key) — the exact object the
		// bytes were promoted to — so relay/deletion address the served version, not the bare descriptor.
		// publishMainKey is non-empty for a main vod upload (the descriptor-less refusal above guarantees it).
		derivedVodKey := ""
		if artifactType == "vod" && publishMainKey != "" {
			derivedVodKey = publishMainKey
		}

		// Build the storage-state analytics event NOW (identity/dtsh enrichment does its reads here,
		// before the transaction opens) so it can be enqueued through the SAME transaction as the S3
		// state change — a committed sync can never be lost to a disconnected Decklog or a crash.
		syncLifecycleEvent := buildArtifactStorageLifecycleEvent(ctx, artifactStorageStateLifecycle{
			artifactHash:    assetHash,
			artifactType:    artifactType,
			tenantID:        tenantID,
			streamID:        streamID,
			streamInternal:  internalName,
			s3URL:           s3URL,
			sizeBytes:       sizeBytes,
			nodeID:          reportingNodeID,
			storageLocation: "local",
			syncStatus:      "synced",
			hot:             true,
			synced:          true,
			finalized:       dtshIncluded,
			frozen:          false,
		})

		// ONE guarded, idempotent transaction. The terminal UPDATE only fires when the row is still
		// in_progress AND the completion matches the EXACT outstanding attempt (attempt id = $5 AND node =
		// $6, both required — a NULL/absent attempt id does NOT match). The attempt id is SERVER-MINTED and
		// echoed by the authenticated node, so completion consumes a Foghorn-assigned operation. tenant_id =
		// $7 (the artifact owner) is partition scoping. A duplicate, stale, or wrong-node completion matches
		// zero rows and the whole transaction is a no-op — no double node-copy, no resurrected lifecycle, no
		// wrong-node attribution. Node-copy, VOD metadata, and the chapter freeze all commit atomically with
		// the artifact promotion. The attempt identity is cleared here.
		// dtshOnly records which committed transition the callback applied, for the post-commit effects.
		dtshOnly := false
		syncTxErr := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
			dtshOnly = false
			q := foghorndb.New(tx)
			applied, err := q.CompleteMainArtifactSync(ctx, foghorndb.CompleteMainArtifactSyncParams{
				S3Url: s3URL, DtshSynced: sql.NullBool{Bool: dtshIncluded, Valid: true}, ArtifactHash: assetHash, SizeBytes: int64(sizeBytes),
				SyncRequestID: sql.NullString{String: requestID, Valid: true}, SyncNodeID: sql.NullString{String: reportingNodeID, Valid: true}, TenantID: guardTenant,
				SyncObjectKey: syncObjectKey, ActiveObjectKey: publishMainKey, ActiveDtshKey: publishDtshKey, IndexVersion: nullIndexVersion(complete.IndexVersion),
			})
			if err != nil {
				return fmt.Errorf("mark artifact as synced: %w", err)
			}
			if applied == 0 {
				// Not an in_progress→synced transition. An incremental .dtsh sync (TriggerDtshSync) runs on
				// an ALREADY-SYNCED artifact and reports back through this same SyncComplete path, so it can
				// never match the in_progress guard. Handle it as its own idempotent transition, authenticated
				// against the persisted DTSH attempt (request + node): set dtsh_synced on the synced row and
				// clear the attempt, then advance the chapter freeze that depends on it — without touching
				// sync_status or node copies. A stale/duplicate/wrong-node dtsh completion matches zero rows
				// (guarded on the attempt identity AND a missing or older stored index) and is a no-op.
				if dtshIncluded {
					// Tenant is MANDATORY here (no wildcard): the metadata pre-read resolved it, and a dtsh
					// completion for an unresolvable tenant must not finalize the index or advance reclaim.
					if tenantID == "" {
						logger.WithField("asset_hash", assetHash).Warn("Ignoring dtsh completion: unresolved tenant")
						return errTxRollbackNoop
					}
					dApplied, dErr := q.CompleteIncrementalDtshSync(ctx, foghorndb.CompleteIncrementalDtshSyncParams{
						ArtifactHash: assetHash, DtshSyncRequestID: sql.NullString{String: requestID, Valid: true},
						DtshSyncNodeID: sql.NullString{String: reportingNodeID, Valid: true}, TenantID: tenantID, ActiveDtshKey: publishDtshKey, IndexVersion: nullIndexVersion(complete.IndexVersion),
					})
					if dErr != nil {
						return fmt.Errorf("apply dtsh sync: %w", dErr)
					}
					if dApplied == 0 {
						// This completion LOST its CAS (a duplicate won, or the row is no longer in the pending-dtsh
						// state). Any object it published (recorded in the freeze_publication_ledger BEFORE the promote)
						// is left for reconcileFreezePublicationLedger to collect durably — it is req-aware, so a live
						// candidate or a still-retrying attempt is never deleted. Roll back and return.
						logger.WithField("asset_hash", assetHash).Debug("Ignoring sync completion: no in_progress attempt and no pending dtsh transition")
						return errTxRollbackNoop
					}
					// The .dtsh index was already PUBLISHED (out of tx) to the fresh publishDtshKey; this transition
					// flipped active_dtsh_key to it. If it superseded a PREVIOUS .dtsh version, that old index is now
					// unreferenced — durably enqueue it.
					if previousActiveDtshKey != "" && previousActiveDtshKey != publishDtshKey {
						if eErr := EnqueueStagingCleanupTx(ctx, tx, previousActiveDtshKey); eErr != nil {
							return fmt.Errorf("enqueue superseded .dtsh cleanup in dtsh sync completion: %w", eErr)
						}
					}
					if chapterID != "" {
						if frzErr := MarkChapterFrozenTx(ctx, tx, chapterID); frzErr != nil {
							return fmt.Errorf("freeze chapter %s in dtsh sync completion: %w", chapterID, frzErr)
						}
					}
					// Durable analytics for the finalization transition, on the same tx (syncLifecycleEvent
					// was built with finalized=dtshIncluded=true for this path).
					if lErr := enqueueArtifactStorageLifecycleTx(ctx, tx, syncLifecycleEvent); lErr != nil {
						return fmt.Errorf("enqueue storage lifecycle in dtsh sync completion: %w", lErr)
					}
					// Durably enqueue the superseded .dtsh staging object for deletion ON this transaction.
					if eErr := EnqueueStagingCleanupTx(ctx, tx, dtshStagingToCleanup); eErr != nil {
						return fmt.Errorf("enqueue .dtsh staging cleanup in dtsh sync completion: %w", eErr)
					}
					// This completion's .dtsh candidate is now LIVE (active_dtsh_key) and its staging is enqueued —
					// clear their publication-ledger rows so the sweep never reconsiders them.
					if lErr := ClearPublicationLedgerTx(ctx, tx, dtshStagingToCleanup, publishDtshKey); lErr != nil {
						return fmt.Errorf("clear publication ledger in dtsh sync completion: %w", lErr)
					}
					dtshOnly = true
					return nil
				}
				// This attempt LOST the guarded CAS (duplicate/stale/wrong-node). Any main/.dtsh object it published
				// was recorded in the freeze_publication_ledger BEFORE the promote, so reconcileFreezePublicationLedger
				// durably collects whichever candidate is orphaned (and its staging) — req-aware, so a live candidate
				// (a concurrent duplicate that won with the SAME key) or a still-retrying attempt is never deleted.
				// Nothing to do inline; roll back and return.
				logger.WithFields(logging.Fields{
					"asset_hash": assetHash,
					"request_id": requestID,
					"node_id":    reportingNodeID,
				}).Debug("Ignoring sync completion that does not match the outstanding attempt (duplicate/stale/wrong-node)")
				return errTxRollbackNoop
			}

			// applied == 1: THIS attempt won the CAS and the pointer flip above published the new object. The main
			// (and any bundled .dtsh) object was already promoted to its fresh candidate key OUTSIDE this
			// transaction, so nothing overwrites a served object and there is no S3 mutation inside the tx. If this
			// re-published over a PREVIOUS version (active_object_key changed), that superseded MEDIA object and the
			// superseded .dtsh index (the OLD active_dtsh_key, when this attempt published a new one) are now
			// unreferenced — durably enqueue them for cleanup on THIS transaction.
			originalKey := ""
			if artifactType == "vod" && previousActiveKey != "" {
				key, originalErr := q.GetKeptVodOriginalKey(ctx, foghorndb.GetKeptVodOriginalKeyParams{ArtifactHash: assetHash, TenantID: tenantID})
				if originalErr != nil && !errors.Is(originalErr, sql.ErrNoRows) {
					return fmt.Errorf("read kept original during sync: %w", originalErr)
				}
				originalKey = key
			}
			if previousActiveKey != "" && previousActiveKey != publishMainKey {
				supersededKeys := []string{previousActiveKey}
				if previousActiveDtshKey != "" && previousActiveDtshKey != publishDtshKey {
					supersededKeys = append(supersededKeys, previousActiveDtshKey)
				}
				for _, sk := range supersededKeys {
					if sk == originalKey {
						continue
					}
					if eErr := EnqueueStagingCleanupTx(ctx, tx, sk); eErr != nil {
						return fmt.Errorf("enqueue superseded object cleanup in sync completion: %w", eErr)
					}
				}
			}
			// When this main upload BUNDLED a .dtsh ($2/dtshIncluded=true), the guarded UPDATE also CLEARED any
			// overlapping incremental .dtsh attempt's identity (a different request id that was in-flight). That
			// attempt may have uploaded its .dtsh staging and even promoted its versioned candidate — neither is
			// derivable once the identity is gone, so enqueue both here. The bundled attempt's own keys use
			// `requestID` (staging is enqueued as dtshStagingToCleanup; candidate is the new active_dtsh_key we keep).
			if dtshIncluded && previousDtshReq != "" && previousDtshReq != requestID && syncObjectKey != "" {
				if eErr := EnqueueDtshAttemptGarbageTx(ctx, tx, syncObjectKey, previousDtshReq); eErr != nil {
					return fmt.Errorf("enqueue superseded incremental .dtsh cleanup in sync completion: %w", eErr)
				}
			}

			// Add this node to cached_nodes (it has a local copy) IN THE SAME TRANSACTION. Pass the synced
			// size so the row and the emitted node-copy transition carry a real size, not zero.
			copyApplied, err := AddCachedNodeCopyTx(ctx, tx, assetHash, reportingNodeID, "", int64(sizeBytes), nodeClockCompletedAtMs)
			if err != nil {
				return fmt.Errorf("add cached node copy in sync completion: %w", err)
			}
			if !copyApplied {
				logger.WithFields(logging.Fields{
					"asset_hash":                 assetHash,
					"node_id":                    reportingNodeID,
					"node_clock_completed_at_ms": nodeClockCompletedAtMs,
				}).Info("Ignoring sync-complete placement superseded by a newer node deletion")
			}

			// For VOD, the s3_key in vod_metadata is the canonical S3 key. On processed-VOD replacement
			// uploads the derived key differs from the original upload key; persist the new value so relay
			// reads the synced location, not the original-upload row.
			if derivedVodKey != "" {
				if dbErr := q.UpsertSyncedVODObjectKey(ctx, foghorndb.UpsertSyncedVODObjectKeyParams{
					ArtifactHash: assetHash, S3Key: sql.NullString{String: derivedVodKey, Valid: true}, Filename: sql.NullString{String: assetHash + "." + format, Valid: true},
				}); dbErr != nil {
					return fmt.Errorf("update vod_metadata.s3_key in sync completion: %w", dbErr)
				}
			}

			// Chapter artifacts (origin_type='dvr_chapter') advance finalized → frozen once both
			// sync_status AND dtsh_synced are true, atomically with this completion. This is the trigger
			// the reclaim sweep waits on; without it source TS segments stay pinned.
			if chapterID != "" {
				if frzErr := MarkChapterFrozenTx(ctx, tx, chapterID); frzErr != nil {
					return fmt.Errorf("freeze chapter %s in sync completion: %w", chapterID, frzErr)
				}
			}

			// Durable storage-state analytics: enqueue the pre-built lifecycle event onto THIS transaction,
			// so the S3 transition and its stats record commit together (no fire-and-forget loss).
			if lErr := enqueueArtifactStorageLifecycleTx(ctx, tx, syncLifecycleEvent); lErr != nil {
				return fmt.Errorf("enqueue storage lifecycle in sync completion: %w", lErr)
			}

			// The staging objects are now superseded by the promoted canonical copies. Enqueue their deletion ON
			// THIS transaction so cleanup is DURABLE: a crash between the promote and commit leaves the staging
			// bytes for an idempotent retry, and once committed the StagingCleanupJob deletes them with retries
			// from the durable queue (never a one-shot best-effort delete that leaks storage on failure).
			for _, sk := range []string{dtshStagingToCleanup} {
				if eErr := EnqueueStagingCleanupTx(ctx, tx, sk); eErr != nil {
					return fmt.Errorf("enqueue staging cleanup in sync completion: %w", eErr)
				}
			}

			// This completion's published candidates are now LIVE (active_object_key / active_dtsh_key) and its
			// staging objects are enqueued above — clear their publication-ledger rows on THIS transaction so the
			// sweep never reconsiders them. Deletes strictly by object_key, so an orphaned .dtsh candidate from a
			// mixed-duplicate peer completion keeps its own ledger row for the sweep.
			if lErr := ClearPublicationLedgerTx(ctx, tx, dtshStagingToCleanup, publishMainKey, publishDtshKey); lErr != nil {
				return fmt.Errorf("clear publication ledger in sync completion: %w", lErr)
			}
			return nil
		})
		if syncTxErr != nil {
			if !errors.Is(syncTxErr, errTxRollbackNoop) {
				logger.WithError(syncTxErr).WithField("asset_hash", assetHash).Error("Sync completion did not commit")
				return fmt.Errorf("commit sync completion: %w", syncTxErr)
			}
			return
		}
		if dtshOnly {
			NotifyCatalogDirty()
			if chapterID != "" {
				logger.WithFields(logging.Fields{"chapter_id": chapterID, "artifact_hash": assetHash}).
					Info("Chapter frozen — source segments eligible for reclaim")
			}
			logger.WithField("asset_hash", assetHash).Info("Incremental .dtsh sync applied")
			return
		}

		// The durable S3 lifecycle is now committed on the authoritative foghorn.artifacts row; the
		// artifact reconciler is the single writer that projects it onto the Commodore catalog. Kick it
		// explicitly on this committed change so the catalog reflects 'synced' promptly.
		NotifyCatalogDirty()
		if chapterID != "" {
			logger.WithFields(logging.Fields{
				"chapter_id":    chapterID,
				"artifact_hash": assetHash,
			}).Info("Chapter frozen — source segments eligible for reclaim")
		}

		logger.WithFields(logging.Fields{
			"asset_hash":    assetHash,
			"s3_url":        s3URL,
			"node_id":       reportingNodeID,
			"dtsh_included": dtshIncluded,
		}).Info("Asset synced to S3, local copy retained")
		// (The storage-state analytics event was enqueued durably inside the committed transaction above.)

		// (A re-published VOD's superseded object is enqueued durably via previousActiveKey in the transaction
		// above — no best-effort post-commit delete.)

	default:
		// A .dtsh sync failure reports through this same path (dtsh_included=false) and runs on an
		// already-synced row, so it NEVER matches the main-upload attempt guard. Attribute it to the
		// persisted DTSH attempt FIRST (tenant-scoped); only a completion that is NOT a known dtsh
		// attempt falls through to the main-upload failure guard. The failure tenant is the identity-resolved
		// owner (ownerTenant), NOT an ad-hoc unscoped hash lookup — both failure guards are tenant-scoped.
		if applyDtshCompletionFailure(ctx, assetHash, reportingNodeID, requestID, errorMsg, ownerTenant, logger) {
			break
		}
		// Shared guarded failure path. Applied only on a real, attempt-matched transition.
		if applySyncCompletionFailure(ctx, assetHash, reportingNodeID, requestID, errorMsg, ownerTenant, complete.GetLocalMissing(), nodeClockCompletedAtMs, logger) {
			logger.WithFields(logging.Fields{"asset_hash": assetHash, "error": errorMsg}).Warn("Asset sync to S3 failed")
		}
	}
	return nil
}

// syncCompletionArtifactDeleted reports whether the artifact a sync completion names is in a terminal deleted state
// (deleted, expired, aborted) for its owner tenant, with that status. An unresolved owner or a failed read reports
// false so the caller's guarded transitions decide.
func syncCompletionArtifactDeleted(ctx context.Context, assetHash, ownerTenant string) (bool, string) {
	if db == nil || strings.TrimSpace(ownerTenant) == "" {
		return false, ""
	}
	st, err := foghorndb.New(db).GetArtifactStatusForTenant(ctx, foghorndb.GetArtifactStatusForTenantParams{
		ArtifactHash: assetHash, TenantID: ownerTenant,
	})
	if err != nil {
		return false, ""
	}
	switch st.String {
	case "deleted", "expired", "aborted":
		return true, st.String
	}
	return false, ""
}

// applySyncCompletionFailure applies a failed / lost_local sync completion as ONE guarded transaction,
// shared by the SyncComplete failure paths. It locks and verifies the EXACT outstanding
// attempt (in_progress + request id + node — no null wildcard, so an unauthenticated/legacy-null row
// cannot be completed; stale recovery returns such rows to retryable). local_missing is a per-NODE
// fact: it orphans THIS node's copy and declares terminal lost_local ONLY when no other complete copy
// survives, otherwise retryable 'failed'. Returns applied=true only on a real transition, so callers
// run post-completion side effects (S3 cleanup) ONLY for a completion that actually matched — never
// for a duplicate/stale/wrong-node one.
func applySyncCompletionFailure(ctx context.Context, assetHash, reportingNodeID, requestID, errorMsg, ownerTenant string, localMissing bool, nodeClockCompletedAtMs int64, logger logging.Logger) (applied bool) {
	if db == nil {
		incArtifactSyncOutcome("failed")
		return false
	}
	if strings.TrimSpace(ownerTenant) == "" {
		// No identity-resolved owner tenant → cannot tenant-scope the guard; fail closed (a settlement is
		// never applied unscoped).
		return false
	}
	var newSyncStatus string
	var deletionOutcome state.NodeArtifactDeletionOutcome
	txErr := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		newSyncStatus, deletionOutcome = "", ""

		// Guard FIRST: lock the row and verify it is the EXACT outstanding attempt (request id + node) while
		// still in_progress, BEFORE any orphaning — that exact match is the authorization, so a
		// stale/unauthenticated/wrong-node completion never drops a copy or mutates state. The lock reads the
		// artifact owner (tenant_id), which scopes the terminal UPDATE below as partition scoping. A query
		// error rejects the completion (fail closed).
		q := foghorndb.New(tx)
		locked, guardErr := q.LockSyncFailureAttempt(ctx, foghorndb.LockSyncFailureAttemptParams{
			ArtifactHash: assetHash, SyncRequestID: sql.NullString{String: requestID, Valid: true},
			SyncNodeID: sql.NullString{String: reportingNodeID, Valid: true}, TenantID: ownerTenant,
		})
		if errors.Is(guardErr, sql.ErrNoRows) {
			logger.WithFields(logging.Fields{"asset_hash": assetHash, "request_id": requestID, "node_id": reportingNodeID}).
				Debug("Ignoring failure completion that does not match the outstanding attempt (duplicate/stale/wrong-node)")
			return errTxRollbackNoop
		}
		lockedTenant, lockedObjectKey := locked.TenantID, locked.SyncObjectKey
		if guardErr != nil {
			return fmt.Errorf("lock artifact for sync failure: %w", guardErr)
		}

		status := "failed"
		if localMissing {
			// Drop the failed node's copy (emit LOST) atomically, then check whether any OTHER node still
			// holds a present, complete copy.
			outcome, delErr := DeleteNodeArtifactTx(ctx, tx, assetHash, reportingNodeID, nodeClockCompletedAtMs)
			if delErr != nil {
				return fmt.Errorf("orphan local_missing node copy: %w", delErr)
			}
			deletionOutcome = outcome
			switch deletionOutcome {
			case state.NodeArtifactDeletionFenced:
				logger.WithFields(logging.Fields{
					"asset_hash":                 assetHash,
					"node_id":                    reportingNodeID,
					"node_clock_completed_at_ms": nodeClockCompletedAtMs,
					"deletion_outcome":           deletionOutcome,
				}).Warn("Ignoring stale local_missing copy state superseded by newer node inventory")
			case state.NodeArtifactDeletionApplied:
				otherComplete, cErr := q.CountOtherCompleteArtifactCopies(ctx, foghorndb.CountOtherCompleteArtifactCopiesParams{ArtifactHash: assetHash, NodeID: reportingNodeID})
				if cErr != nil {
					return fmt.Errorf("count surviving copies: %w", cErr)
				}
				if otherComplete == 0 {
					status = "lost_local" // no viable source remains → terminal
				}
			case state.NodeArtifactDeletionAbsent:
				// Absence is not proof that no viable source exists: inventory may not
				// have observed the reporting copy yet. Keep the attempt retryable.
			case state.NodeArtifactDeletionParentMissing:
				logger.WithField("asset_hash", assetHash).Error("sync failure lost its locked artifact parent")
				return errTxRollbackNoop
			default:
				logger.WithFields(logging.Fields{"asset_hash": assetHash, "deletion_outcome": deletionOutcome}).Error("sync failure received an unknown deletion outcome")
				return errTxRollbackNoop
			}
		}

		// The row is already locked+guarded above; this UPDATE keys on the hash under the artifact-owner
		// tenant (tenant_id = $4, partition scoping from the locked row). The attempt identity is cleared.
		if uErr := q.FailMainArtifactSync(ctx, foghorndb.FailMainArtifactSyncParams{ArtifactHash: assetHash, SyncStatus: status, ErrorMessage: errorMsg, TenantID: lockedTenant}); uErr != nil {
			return fmt.Errorf("record sync failure: %w", uErr)
		}
		// This failure WON the row lock, so the concurrent SUCCESS (if any) for the SAME attempt lost its CAS. The
		// success may have already PUBLISHED its candidate objects (main + .dtsh) outside its transaction — and its
		// own lost-CAS cleanup is only best-effort. So durably enqueue, ON this transaction, BOTH the attempt's
		// staging objects AND its published candidates (all deterministic from lockedObjectKey + requestID). The
		// identity is cleared here, so no future attempt reuses these keys. Descriptor-less rows enqueue nothing.
		if lockedObjectKey != "" {
			for _, key := range []string{
				FreezeStagingKey(lockedObjectKey, requestID),
				FreezeStagingKey(lockedObjectKey+".dtsh", requestID),
				FreezePublishKey(lockedObjectKey, requestID),
				FreezePublishDtshKey(lockedObjectKey, requestID),
			} {
				if eErr := EnqueueStagingCleanupTx(ctx, tx, key); eErr != nil {
					return fmt.Errorf("enqueue cleanup on sync failure: %w", eErr)
				}
			}
		}
		newSyncStatus = status
		return nil
	})
	if deletionOutcome != "" {
		ObserveArtifactDeletionOutcome(string(deletionOutcome))
	}
	if txErr != nil {
		if !errors.Is(txErr, errTxRollbackNoop) {
			logger.WithError(txErr).WithField("asset_hash", assetHash).Error("Sync failure did not commit")
		}
		return false
	}
	incArtifactSyncOutcome(newSyncStatus)
	// lost_local means nothing was uploaded from this node — the caller must not run S3 cleanup.
	return newSyncStatus == "failed"
}

type artifactStorageStateLifecycle struct {
	artifactHash    string
	artifactType    string
	tenantID        string
	streamID        string
	streamInternal  string
	s3URL           string
	sizeBytes       uint64
	nodeID          string
	storageLocation string
	syncStatus      string
	hot             bool
	synced          bool
	finalized       bool
	frozen          bool
}

// buildArtifactStorageLifecycleEvent enriches + constructs the storage-state lifecycle proto for a
// successful S3 state transition WITHOUT Decklog gating and WITHOUT emitting. The caller enqueues the
// returned event through its OWN transaction (durable outbox via enqueueArtifactStorageLifecycleTx),
// so a committed S3 transition can never be lost to a disconnected drain client or a process exit.
// Enrichment (identity resolve, dtsh lookup) runs here, BEFORE the caller opens its transaction, so no
// network/DB round-trip is held during the commit. Returns nil for an unknown/unresolved type.
func buildArtifactStorageLifecycleEvent(ctx context.Context, state artifactStorageStateLifecycle) any {
	if state.artifactHash == "" {
		return nil
	}
	if state.tenantID == "" || state.artifactType == "" {
		artifactType, tenantID, streamInternal, streamID := artifactLifecycleIdentity(ctx, state.artifactHash)
		if state.artifactType == "" {
			state.artifactType = artifactType
		}
		if state.tenantID == "" {
			state.tenantID = tenantID
		}
		if state.streamInternal == "" {
			state.streamInternal = streamInternal
		}
		if state.streamID == "" {
			state.streamID = streamID
		}
	}
	if state.artifactType != "dvr" && state.frozen && state.synced && !state.finalized {
		state.finalized = dtshSyncedForArtifact(ctx, state.artifactHash)
	}
	switch state.artifactType {
	case "clip":
		return &ipcpb.ClipLifecycleData{
			Stage:              ipcpb.ClipLifecycleData_STAGE_DONE,
			ClipHash:           state.artifactHash,
			S3Url:              stringPtrIfNotEmpty(state.s3URL),
			SizeBytes:          uint64PtrIfNonZero(state.sizeBytes),
			NodeId:             stringPtrIfNotEmpty(state.nodeID),
			TenantId:           stringPtrIfNotEmpty(state.tenantID),
			StreamId:           stringPtrIfNotEmpty(state.streamID),
			StreamInternalName: stringPtrIfNotEmpty(state.streamInternal),
			StorageLocation:    stringPtrIfNotEmpty(state.storageLocation),
			SyncStatus:         stringPtrIfNotEmpty(state.syncStatus),
			HasLocalCopy:       boolPtr(state.hot),
			IsSynced:           boolPtr(state.synced),
			IsFinalized:        boolPtr(state.finalized),
			ProgressPercent:    uint32Ptr(100),
			CompletedAt:        int64Ptr(time.Now().Unix()),
		}
	case "vod":
		return &ipcpb.VodLifecycleData{
			Status:          ipcpb.VodLifecycleData_STATUS_COMPLETED,
			VodHash:         state.artifactHash,
			S3Url:           stringPtrIfNotEmpty(state.s3URL),
			SizeBytes:       uint64PtrIfNonZero(state.sizeBytes),
			NodeId:          stringPtrIfNotEmpty(state.nodeID),
			TenantId:        stringPtrIfNotEmpty(state.tenantID),
			StorageLocation: stringPtrIfNotEmpty(state.storageLocation),
			SyncStatus:      stringPtrIfNotEmpty(state.syncStatus),
			HasLocalCopy:    boolPtr(state.hot),
			IsSynced:        boolPtr(state.synced),
			IsFinalized:     boolPtr(state.finalized),
			ProgressPct:     int32Ptr(100),
			CompletedAt:     int64Ptr(time.Now().Unix()),
		}
	case "dvr":
		// A recording's replay index lives on each chapter, so the parent
		// carries no finalized state (IsFinalized stays unset).
		return &ipcpb.DVRLifecycleData{
			Status:             ipcpb.DVRLifecycleData_STATUS_STOPPED,
			DvrHash:            state.artifactHash,
			SizeBytes:          uint64PtrIfNonZero(state.sizeBytes),
			NodeId:             stringPtrIfNotEmpty(state.nodeID),
			TenantId:           stringPtrIfNotEmpty(state.tenantID),
			StreamId:           stringPtrIfNotEmpty(state.streamID),
			StreamInternalName: stringPtrIfNotEmpty(state.streamInternal),
			StorageLocation:    stringPtrIfNotEmpty(state.storageLocation),
			SyncStatus:         stringPtrIfNotEmpty(state.syncStatus),
			HasLocalCopy:       boolPtr(state.hot),
			IsSynced:           boolPtr(state.synced),
		}
	default:
		return nil
	}
}

// enqueueArtifactStorageLifecycleTx writes a pre-built storage-state lifecycle event onto the caller's
// transaction, so it commits atomically with the S3 state change. Delivery is the drain worker's job;
// Decklog connectivity affects DRAINING, not capture.
func enqueueArtifactStorageLifecycleTx(ctx context.Context, tx *sql.Tx, event any) error {
	switch e := event.(type) {
	case *ipcpb.ClipLifecycleData:
		if e.GetTenantId() == "" {
			return fmt.Errorf("clip storage lifecycle event for %s missing tenant — refusing to commit state without an attributable analytics event", e.GetClipHash())
		}
		return artifactoutbox.EnqueueClipLifecycleTx(ctx, tx, e)
	case *ipcpb.VodLifecycleData:
		if e.GetTenantId() == "" {
			return fmt.Errorf("vod storage lifecycle event for %s missing tenant — refusing to commit state without an attributable analytics event", e.GetVodHash())
		}
		return artifactoutbox.EnqueueVodLifecycleTx(ctx, tx, e)
	case *ipcpb.DVRLifecycleData:
		if e.GetTenantId() == "" {
			return fmt.Errorf("dvr storage lifecycle event for %s missing tenant — refusing to commit state without an attributable analytics event", e.GetDvrHash())
		}
		return artifactoutbox.EnqueueDVRLifecycleTx(ctx, tx, e)
	default:
		// A nil or unknown event means buildArtifactStorageLifecycleEvent couldn't resolve the
		// artifact's type/identity. The promised analytics record can't be produced, so the state
		// transaction must NOT commit silently without it — roll back and let the completion retry.
		return fmt.Errorf("unresolved storage lifecycle event (%T) — refusing to commit S3 state change without its analytics record", event)
	}
}

func artifactLifecycleIdentity(ctx context.Context, artifactHash string) (artifactType, tenantID, streamInternal, streamID string) {
	resolver := identity.Default()
	if resolver == nil || artifactHash == "" {
		return "", "", "", ""
	}
	id, err := resolver.ResolveArtifact(ctx, artifactHash, "")
	if err != nil {
		return "", "", "", ""
	}
	return id.Kind, id.TenantID, id.StreamInternalName, id.StreamID
}

// resolveLifecycleStreamID maps a source internal name to its stream UUID
// via the identity facade. Lifecycle events without a valid stream UUID are
// dropped by periscope-ingest, so emitters backfill it here.
func resolveLifecycleStreamID(ctx context.Context, streamInternalName string) string {
	resolver := identity.Default()
	if resolver == nil || streamInternalName == "" {
		return ""
	}
	rctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	id, err := resolver.ResolveStream(rctx, streamInternalName)
	if err != nil {
		return ""
	}
	return id.StreamID
}

func dtshSyncedForArtifact(ctx context.Context, artifactHash string) bool {
	if db == nil || artifactHash == "" {
		return false
	}
	synced, err := foghorndb.New(db).DtshSyncedForArtifact(ctx, artifactHash)
	if err != nil {
		return false
	}
	return synced
}

func stringPtrIfNotEmpty(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func uint64PtrIfNonZero(v uint64) *uint64 {
	if v == 0 {
		return nil
	}
	return &v
}

func uint32Ptr(v uint32) *uint32 { return &v }

func int32Ptr(v int32) *int32 { return &v }

func int64Ptr(v int64) *int64 { return &v }

func boolPtr(v bool) *bool { return &v }

const tlsStateNoCert = "<no-cert>"

var lastPushedTLSState sync.Map // connID -> tls state fingerprint (cert hash or tlsStateNoCert)

// StartCertRefreshLoop periodically re-checks TLS certificates for all connected
// Helmsman nodes and re-pushes ConfigSeed when a cert has been renewed.
func StartCertRefreshLoop(ctx context.Context, interval time.Duration, log logging.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	publicTicker := time.NewTicker(30 * time.Second)
	defer publicTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-certRefreshRequests:
			refreshPublicTLSBundlesContext(ctx, log)
		case <-publicTicker.C:
			refreshPublicTLSBundlesContext(ctx, log)
		case <-ticker.C:
			refreshTLSBundles(log)
		}
	}
}

func refreshPublicTLSBundles(log logging.Logger) {
	refreshPublicTLSBundlesContext(context.Background(), log)
}

func refreshPublicTLSBundlesContext(ctx context.Context, log logging.Logger) {
	// The external listener serves public identities only. Its mesh listener
	// independently owns the file-based internal certificate.
	if serverCert.Loaded() {
		bundles := []*ipcpb.TLSCertBundle{}
		assigned := servedClusterIDsForTLS()
		sort.Strings(assigned)
		rootDomain := platformRootDomain()
		navBundles, certErr := fetchServedClusterTLSBundles(ctx, rootDomain)
		if certErr == nil && len(navBundles) > 0 {
			bundles = append(bundles, navBundles...)
		} else if navigatorClient != nil {
			if certErr == nil {
				certErr = fmt.Errorf("no served cluster TLS bundles found")
			}
			log.WithError(certErr).Warn("Skipping server TLS refresh because Navigator ACME bundles are unavailable")
			return
		}
		if len(bundles) > 0 {
			publicCertAssignmentMu.Lock()
			current := servedClusterIDsForTLS()
			sort.Strings(current)
			if !slices.Equal(assigned, current) {
				publicCertAssignmentMu.Unlock()
				requestCertRefresh()
				return
			}
			err := serverCert.StoreBundles(bundles)
			publicCertAssignmentMu.Unlock()
			if err == nil {
				bundleIDs := make([]string, 0, len(bundles))
				for _, bundle := range bundles {
					bundleIDs = append(bundleIDs, bundle.GetBundleId())
				}
				log.WithField("bundle_ids", bundleIDs).Debug("Refreshed server TLS certificates")
			}
		}
	}

}

func refreshTLSBundles(log logging.Logger) {
	refreshPublicTLSBundles(log)

	registry.mu.RLock()
	nodes := make([]struct {
		connID      string // registry key (used for SendConfigSeed)
		canonicalID string // QM-resolved node ID (used for resolveClusterTLSBundle)
		peerAddr    string
	}, 0, len(registry.conns))
	for id, c := range registry.conns {
		cid := c.canonicalID
		if cid == "" {
			cid = id
		}
		nodes = append(nodes, struct {
			connID      string
			canonicalID string
			peerAddr    string
		}{id, cid, c.peerAddr})
	}
	registry.mu.RUnlock()

	if len(nodes) == 0 {
		return
	}

	seedCaBundle := readConfiguredCABundle()

	for _, n := range nodes {
		// composeConfigSeed resolves the FULL bundle set:
		//   - cluster TLS bundle (from fetchClusterTLSBundle internally)
		//   - platform-edge / pool-assigned multi-SAN (when applicable)
		//   - per-tenant *.{tenant}.cdn.{root} bundles (from
		//     fetchTenantBundles)
		// Fingerprinting on JUST the cluster bundle would mask tenant
		// bundle changes; adding/removing a paying tenant's cluster
		// subscription would never trigger a push until the cluster
		// bundle itself rotated. Fingerprint the full set instead.
		mode := resolveOperationalMode(n.canonicalID, ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_UNSPECIFIED)
		seed, fallback := composeConfigSeedCandidate(n.canonicalID, nil, n.peerAddr, mode, "")
		stripWildcardSiteWithoutTLS(seed)

		preview := seed
		if lastGood, loadErr := loadLastConfigSeed(context.Background(), n.connID); loadErr == nil && lastGood != nil {
			preview = mergeConfigSeedFallback(seed, lastGood, fallback)
		} else if loadErr != nil && !errors.Is(loadErr, sql.ErrNoRows) {
			log.WithError(loadErr).WithField("node_id", n.canonicalID).Warn("Failed to preview durable TLS authority")
		}
		nextState := tlsBundleSetState(preview.GetTlsBundles(), seedCaBundle)

		prev, ok := lastPushedTLSState.Load(n.connID)
		if prevState, isString := prev.(string); ok && isString && prevState == nextState {
			continue
		}

		if err := SendConfigSeedWithFallback(n.connID, seed, fallback); err != nil {
			log.WithError(err).WithField("node_id", n.canonicalID).Warn("Failed to push renewed TLS bundles")
			continue
		}

		lastPushedTLSState.Store(n.connID, nextState)
		bundleCount := len(seed.GetTlsBundles())
		clusterDomain := ""
		if seed.GetTls() != nil {
			clusterDomain = seed.GetTls().GetDomain()
		}
		if bundleCount == 0 {
			log.WithFields(logging.Fields{
				"node_id": n.canonicalID,
				"conn_id": n.connID,
			}).Info("Removed TLS bundles from edge after navigator reported no certificates")
			continue
		}

		log.WithFields(logging.Fields{
			"node_id":        n.canonicalID,
			"conn_id":        n.connID,
			"bundle_count":   bundleCount,
			"cluster_domain": clusterDomain,
		}).Info("Pushed refreshed TLS bundle set to edge")
	}
}

func stripWildcardSiteWithoutTLS(seed *ipcpb.ConfigSeed) {
	if seed == nil || seed.GetTls() != nil || seed.GetSite() == nil {
		return
	}
	if strings.HasPrefix(seed.GetSite().GetSiteAddress(), "*.") {
		seed.Site = nil
	}
}

// Tests replace these to check a local server without waiting.
var (
	activationProbeRoots = x509.SystemCertPool
	activationProbeWait  = 5 * time.Second
)

// probeEdgeActivation verifies an edge node's HTTPS endpoint is serving with a valid
// TLS certificate after ConfigSeed delivery. Retries every 5s for up to 60s.
// On success, marks the node as probe-verified so the load balancer includes it.
// On failure, closes the gRPC stream to force re-enrollment.
func probeEdgeActivation(nodeID, edgeDomain, connID string) {
	if edgeDomain == "" {
		registry.log.WithField("node_id", nodeID).Warn("No edge domain for activation probe, auto-verifying")
		state.DefaultManager().SetProbeVerified(nodeID, true)
		return
	}

	systemRoots, err := activationProbeRoots()
	if err != nil {
		registry.log.WithError(err).Warn("Failed to load system cert pool for activation probe, auto-verifying")
		state.DefaultManager().SetProbeVerified(nodeID, true)
		return
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		// A redirect is the edge's answer. Its target could be any address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    systemRoots,
				MinVersion: tls.VersionTLS12,
			},
		},
	}

	probeURL := "https://" + edgeDomain + "/"
	maxAttempts := 12
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		time.Sleep(activationProbeWait)

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, probeURL, nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			registry.log.WithFields(logging.Fields{
				"node_id": nodeID, "domain": edgeDomain,
				"attempt": attempt, "error": err,
			}).Debug("Activation probe failed")
			continue
		}
		resp.Body.Close()

		// 503 = still serving bootstrap page, not activated yet
		if resp.StatusCode == http.StatusServiceUnavailable {
			registry.log.WithFields(logging.Fields{
				"node_id": nodeID, "domain": edgeDomain, "attempt": attempt,
			}).Debug("Activation probe got 503 (bootstrap), retrying")
			continue
		}

		// Any non-503 response with valid TLS = activated
		state.DefaultManager().SetProbeVerified(nodeID, true)
		registry.log.WithFields(logging.Fields{
			"node_id": nodeID, "domain": edgeDomain, "attempt": attempt,
		}).Info("Edge activation probe succeeded")
		return
	}

	// All attempts exhausted — disconnect the node so Helmsman re-enrolls
	registry.log.WithFields(logging.Fields{
		"node_id": nodeID, "domain": edgeDomain,
	}).Warn("Edge activation probe failed after all attempts, disconnecting node")

	registry.mu.Lock()
	c := registry.conns[connID]
	if c != nil {
		// Send error before removing so Helmsman knows why it was disconnected
		if err := sendControlError(c.stream, "ACTIVATION_FAILED", "edge proxy did not activate within timeout"); err != nil {
			registry.log.WithError(err).WithField("node_id", nodeID).Warn("Failed to send activation failure to node")
		}
		delete(registry.conns, connID)
		if nodeID != connID {
			if cc, ok := registry.conns[nodeID]; ok && cc.stream == c.stream {
				delete(registry.conns, nodeID)
			}
		}
	}
	registry.mu.Unlock()

	if c != nil {
		state.DefaultManager().MarkNodeDisconnected(connID)
		if nodeID != connID {
			state.DefaultManager().MarkNodeDisconnected(nodeID)
		}
	}
}

func fetchClusterTLSBundle(nodeID string) (*ipcpb.TLSCertBundle, bool, error) {
	if quartermasterClient == nil || navigatorClient == nil {
		return nil, false, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	node, err := quartermasterClient.GetNodeByLogicalName(ctx, nodeID)
	if err != nil {
		return nil, false, err
	}
	if node == nil || strings.TrimSpace(node.GetClusterId()) == "" {
		return nil, false, nil
	}

	rootDomain := platformRootDomain()
	return fetchClusterTLSBundleByClusterID(node.GetClusterId(), rootDomain)
}

func fetchClusterTLSBundleByClusterID(clusterID, rootDomain string) (*ipcpb.TLSCertBundle, bool, error) {
	return fetchClusterTLSBundleByClusterIDContext(context.Background(), clusterID, rootDomain)
}

func fetchClusterTLSBundleByClusterIDContext(ctx context.Context, clusterID, rootDomain string) (*ipcpb.TLSCertBundle, bool, error) {
	if navigatorClient == nil {
		return nil, false, errors.New("cluster TLS authority is unavailable")
	}
	bundleID, wildcardDomain, ok, lookupErr := desiredClusterTLSBundleLookupContext(ctx, clusterID, rootDomain)
	if lookupErr != nil {
		return nil, false, lookupErr
	}
	if !ok {
		return nil, false, fmt.Errorf("cluster %q has no valid TLS bundle identity", clusterID)
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	certResp, certErr := navigatorClient.GetTLSBundle(ctx, &dnspb.GetTLSBundleRequest{BundleId: bundleID})
	if certErr != nil {
		return nil, false, certErr
	}
	found, presenceErr := navigatorTLSBundleFound(certResp)
	if presenceErr != nil {
		return nil, false, presenceErr
	}
	if !found {
		return nil, false, nil
	}

	return &ipcpb.TLSCertBundle{
		CertPem:       certResp.GetCertPem(),
		KeyPem:        certResp.GetKeyPem(),
		Domain:        wildcardDomain,
		ExpiresAt:     certResp.GetExpiresAt(),
		BundleId:      bundleID,
		SiteAddresses: []string{wildcardDomain},
		Version:       certResp.GetVersion(),
	}, true, nil
}

// navigatorTLSBundleFound keeps absence distinct from a failed authority read.
// Callers may remove durable material only for a non-nil, error-free response
// that explicitly reports found=false.
func navigatorTLSBundleFound(resp *dnspb.GetTLSBundleResponse) (bool, error) {
	if resp == nil {
		return false, errors.New("navigator returned an empty TLS bundle response")
	}
	if errText := strings.TrimSpace(resp.GetError()); errText != "" {
		return false, fmt.Errorf("navigator: %s", errText)
	}
	return resp.GetFound(), nil
}

func waitForServedClusterTLSBundles(ctx context.Context, rootDomain string) ([]*ipcpb.TLSCertBundle, error) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	var lastErr error
	for {
		bundles, err := fetchServedClusterTLSBundles(ctx, rootDomain)
		if err == nil && len(bundles) > 0 {
			return bundles, nil
		}
		if err != nil {
			lastErr = err
		}

		select {
		case <-ctx.Done():
			if lastErr != nil {
				return nil, fmt.Errorf("%w: %w", ctx.Err(), lastErr)
			}
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func fetchServedClusterTLSBundles(ctx context.Context, rootDomain string) ([]*ipcpb.TLSCertBundle, error) {
	return collectServedClusterTLSBundles(servedClusterIDsForTLS(), func(clusterID string) (*ipcpb.TLSCertBundle, bool, error) {
		return fetchClusterTLSBundleByClusterIDContext(ctx, clusterID, rootDomain)
	})
}

func collectServedClusterTLSBundles(clusterIDs []string, fetch func(string) (*ipcpb.TLSCertBundle, bool, error)) ([]*ipcpb.TLSCertBundle, error) {
	if len(clusterIDs) == 0 {
		return nil, nil
	}
	bundles := make([]*ipcpb.TLSCertBundle, 0, len(clusterIDs))
	for _, clusterID := range clusterIDs {
		bundle, found, err := fetch(clusterID)
		if err != nil {
			return nil, fmt.Errorf("fetch TLS bundle for served cluster %q: %w", clusterID, err)
		}
		if found && bundle != nil {
			bundles = append(bundles, bundle)
		}
	}
	return bundles, nil
}

func servedClusterIDsForTLS() []string {
	seen := map[string]struct{}{}
	out := []string{}
	add := func(clusterID string) {
		clusterID = strings.TrimSpace(clusterID)
		if clusterID == "" {
			return
		}
		if _, ok := seen[clusterID]; ok {
			return
		}
		seen[clusterID] = struct{}{}
		out = append(out, clusterID)
	}
	add(localClusterID)
	for _, clusterID := range ServedClustersSnapshot() {
		add(clusterID)
	}
	return out
}

func clusterTLSBundleLookup(clusterID, rootDomain string) (string, string, bool) {
	return clusterTLSBundleLookupContext(context.Background(), clusterID, rootDomain)
}

func clusterTLSBundleLookupContext(ctx context.Context, clusterID, rootDomain string) (string, string, bool) {
	rootDomain = strings.Trim(strings.TrimSpace(rootDomain), ".")
	if rootDomain == "" {
		return "", "", false
	}

	clusterName := ""
	if getClusterFn != nil {
		lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		cluster, err := getClusterFn(lookupCtx, strings.TrimSpace(clusterID))
		cancel()
		if err == nil && cluster != nil {
			clusterName = cluster.GetClusterName()
		}
	}

	slug := pkgdns.ClusterSlug(clusterID, clusterName)
	if slug == "" || slug == "default" {
		return "", "", false
	}
	wildcardDomain := fmt.Sprintf("*.%s.%s", slug, rootDomain)
	return "cluster:" + slug, wildcardDomain, true
}

func desiredClusterTLSBundleLookup(clusterID, rootDomain string) (string, string, bool, error) {
	return desiredClusterTLSBundleLookupContext(context.Background(), clusterID, rootDomain)
}

func desiredClusterTLSBundleLookupContext(ctx context.Context, clusterID, rootDomain string) (string, string, bool, error) {
	legacyBundleID, wildcardDomain, ok := clusterTLSBundleLookupContext(ctx, clusterID, rootDomain)
	if !ok {
		return "", "", false, nil
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	after := ""
	for {
		pagination := &commonpb.CursorPaginationRequest{First: 100}
		if after != "" {
			pagination.After = &after
		}
		resp, err := listTLSBundlesFn(ctx, strings.TrimSpace(clusterID), pagination)
		if err != nil {
			return "", "", false, fmt.Errorf("list desired TLS bundles for cluster %q: %w", clusterID, err)
		}
		for _, bundle := range resp.GetBundles() {
			if tlsBundleCoversDomain(bundle.GetDomains(), wildcardDomain) {
				bundleID := strings.TrimSpace(bundle.GetBundleId())
				if bundleID == "" {
					return "", "", false, fmt.Errorf("desired TLS bundle for cluster %q and domain %q has an empty bundle ID", clusterID, wildcardDomain)
				}
				return bundleID, wildcardDomain, true, nil
			}
		}

		page := resp.GetPagination()
		if page == nil || !page.GetHasNextPage() {
			break
		}
		next := strings.TrimSpace(page.GetEndCursor())
		if next == "" || next == after {
			return "", "", false, fmt.Errorf("list desired TLS bundles for cluster %q returned invalid pagination", clusterID)
		}
		after = next
	}

	return legacyBundleID, wildcardDomain, true, nil
}

func tlsBundleCoversDomain(domains []string, target string) bool {
	target = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(target)), ".")
	for _, domain := range domains {
		if strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".") == target {
			return true
		}
	}
	return false
}

func tlsBundleState(bundle *ipcpb.TLSCertBundle) string {
	return tlsMaterialState(bundle, nil)
}

// tlsBundleSetState fingerprints the full ordered set of TLS bundles
// plus the CA bundle. Used by the refresh loop to dedup pushes: a
// change in any tenant or platform bundle (added, removed, or rotated)
// produces a different fingerprint, which guarantees the next refresh
// pushes a fresh ConfigSeed instead of stalling on the cluster bundle's
// fingerprint alone.
func tlsBundleSetState(bundles []*ipcpb.TLSCertBundle, caBundle []byte) string {
	if len(bundles) == 0 && len(caBundle) == 0 {
		return tlsStateNoCert
	}
	payload := make([]byte, 0, len(caBundle)+512)
	for _, b := range bundles {
		if b == nil {
			continue
		}
		payload = append(payload, b.GetBundleId()...)
		payload = append(payload, '\x00')
		payload = append(payload, b.GetCertPem()...)
		payload = append(payload, '\x00')
		payload = append(payload, b.GetKeyPem()...)
		payload = append(payload, '\x00')
		payload = append(payload, b.GetDomain()...)
		payload = append(payload, '\x00')
		payload = append(payload, b.GetVersion()...)
		for _, address := range b.GetSiteAddresses() {
			payload = append(payload, '\x00')
			payload = append(payload, address...)
		}
		payload = fmt.Appendf(payload, "\x00%d", b.GetExpiresAt())
		payload = append(payload, '\x00')
	}
	payload = append(payload, caBundle...)
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func tlsMaterialState(bundle *ipcpb.TLSCertBundle, caBundle []byte) string {
	if bundle == nil && len(caBundle) == 0 {
		return tlsStateNoCert
	}
	payload := make([]byte, 0, len(caBundle)+128)
	if bundle != nil {
		payload = append(payload, bundle.GetCertPem()...)
		payload = append(payload, '\x00')
		payload = append(payload, bundle.GetKeyPem()...)
		payload = append(payload, '\x00')
		payload = append(payload, bundle.GetDomain()...)
		payload = fmt.Appendf(payload, "\x00%d", bundle.GetExpiresAt())
	}
	payload = append(payload, '\x00')
	payload = append(payload, caBundle...)
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func readConfiguredCABundle() []byte {
	caPath := appconfig.Current().CAPath
	if caPath == "" {
		return nil
	}
	caBundle, err := os.ReadFile(caPath)
	if err != nil {
		logging.NewLogger().WithError(err).WithField("path", caPath).Warn("Failed to read configured gRPC CA bundle")
		return nil
	}
	if len(caBundle) == 0 {
		return nil
	}
	return caBundle
}

type EdgeProvisioningServer struct {
	foghornpb.UnimplementedEdgeProvisioningServiceServer
}

func RegisterEdgeProvisioningService(srv *grpc.Server) {
	foghornpb.RegisterEdgeProvisioningServiceServer(srv, &EdgeProvisioningServer{})
}

func (s *EdgeProvisioningServer) PreRegisterEdge(ctx context.Context, req *foghornpb.PreRegisterEdgeRequest) (*foghornpb.PreRegisterEdgeResponse, error) {
	token := strings.TrimSpace(req.GetEnrollmentToken())
	if token == "" {
		return nil, status.Errorf(codes.InvalidArgument, "enrollment_token is required")
	}

	// Validate token without consuming. PreRegisterEdge is advisory only — it
	// previews edge identity and stages TLS certs but creates no database
	// records. Consumption is deferred to BootstrapEdgeNode, which creates
	// the infrastructure_nodes record. Consuming here would burn single-use
	// tokens before Helmsman can enroll via BootstrapEdgeNode.
	//
	// The caller is Bridge or an operator's CLI, not the machine, so its address
	// says nothing about a token's address binding. BootstrapEdgeNode enforces
	// that on the machine's own connection.
	validateFn := validateBootstrapTokenFn
	if validateFn == nil {
		if quartermasterClient == nil {
			return nil, status.Error(codes.Unavailable, "enrollment service unavailable")
		}
		validateFn = func(c context.Context, t string) (*quartermasterpb.ValidateBootstrapTokenResponse, error) {
			return quartermasterClient.ValidateBootstrapTokenEx(c, &quartermasterpb.ValidateBootstrapTokenRequest{
				Token:   t,
				Consume: false,
			})
		}
	}
	valCtx, valCancel := context.WithTimeout(ctx, 15*time.Second)
	defer valCancel()
	valResp, valErr := validateFn(valCtx, token)
	if valErr != nil {
		return nil, status.Errorf(codes.Unavailable, "token validation failed: %v", valErr)
	}
	if !valResp.GetValid() {
		return nil, status.Error(codes.Unauthenticated, "invalid enrollment token")
	}
	if valResp.GetKind() != "edge_node" {
		return nil, status.Errorf(codes.PermissionDenied, "token kind %q is not valid for edge enrollment", valResp.GetKind())
	}

	if owner := strings.TrimSpace(valResp.GetBootstrapControlCellId()); owner != "" && owner != strings.TrimSpace(localClusterID) {
		return nil, grpcutil.BootstrapPendingError(grpcutil.BootstrapControlCellChanged, time.Second)
	}

	// Use token's bound cluster_id if available, otherwise fall back to env
	clusterID := valResp.GetClusterId()
	if clusterID == "" {
		clusterID = localClusterID
	}
	if clusterID == "" {
		clusterID = "default"
	}
	clusterSlug := pkgdns.SanitizeLabel(clusterID)
	if clusterSlug == "" {
		clusterSlug = "default"
	}
	AddServedCluster(clusterID)

	nodeID := normalizePreferredEdgeNodeID(req.GetPreferredNodeId())
	named := nodeID != ""
	if !named {
		b := make([]byte, 6)
		if _, randErr := rand.Read(b); randErr != nil {
			return nil, fmt.Errorf("generate random node ID: %w", randErr)
		}
		nodeID = hex.EncodeToString(b)
	}

	rootDomain := platformRootDomain()

	edgeDomain := pkgdns.EdgeNodeFQDN(nodeID, clusterSlug, rootDomain)
	poolDomain := fmt.Sprintf("edge.%s.%s", clusterSlug, rootDomain)
	foghornAddr := net.JoinHostPort("foghorn."+clusterSlug+"."+rootDomain, strconv.Itoa(appconfig.Current().ExternalGRPCPort()))
	if !allowInsecureControlGRPC() {
		if _, certErr := serverCert.GetCertificate(&tls.ClientHelloInfo{ServerName: "foghorn." + clusterSlug + "." + rootDomain}); certErr != nil {
			requestCertRefresh()
			return nil, grpcutil.BootstrapPendingError(grpcutil.BootstrapPublicIdentityPending, 2*time.Second)
		}
	}

	if named {
		if ownerErr := checkPreRegisteredNode(ctx, nodeID, clusterID); ownerErr != nil {
			return nil, ownerErr
		}
	}

	resp := &foghornpb.PreRegisterEdgeResponse{
		NodeId:           nodeID,
		EdgeDomain:       edgeDomain,
		PoolDomain:       poolDomain,
		ClusterSlug:      clusterSlug,
		ClusterId:        clusterID,
		FoghornGrpcAddr:  foghornAddr,
		InternalCaBundle: readConfiguredCABundle(),
	}
	// The telemetry token is a credential, so the holder of an address-bound
	// token gets it only in the machine's ConfigSeed, after enrollment.
	if !valResp.GetAddressBound() {
		resp.Telemetry = buildEdgeTelemetryConfig(nodeID, clusterID, strings.TrimSpace(valResp.GetTenantId()))
	}

	return resp, nil
}

// checkPreRegisteredNode applies BootstrapEdgeNode's rules for a named node
// before anything is signed for its ID: an existing node must be in the
// enrollment token's cluster and neither evicted nor retired.
func checkPreRegisteredNode(ctx context.Context, nodeID, clusterID string) error {
	if getNodeOwnerFn == nil {
		return status.Error(codes.Unavailable, "enrollment service unavailable")
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	node, err := getNodeOwnerFn(lookupCtx, nodeID)
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return status.Errorf(codes.Unavailable, "node lookup failed: %v", err)
	}
	if quartermasterpb.NodeStatusIsTerminal(node.GetNodeStatus()) {
		return status.Errorf(codes.PermissionDenied, "node %s is evicted or retired", nodeID)
	}
	if node.GetClusterId() != clusterID {
		return status.Errorf(codes.FailedPrecondition, "node name %s is already in use; choose another", nodeID)
	}
	return nil
}

func processValidateEdgeToken(requestID string, req *ipcpb.ValidateEdgeTokenRequest, nodeID string, stream ipcpb.HelmsmanControl_ConnectServer, logger logging.Logger) {
	token := req.GetToken()
	resp := &ipcpb.ValidateEdgeTokenResponse{Valid: false}

	if token == "" || CommodoreClient == nil {
		sendEdgeTokenResponse(requestID, stream, resp, logger)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	apiResp, err := CommodoreClient.ValidateAPIToken(ctx, token)
	if err != nil {
		logger.WithError(err).WithField("node_id", nodeID).Warn("Edge token validation failed")
		sendEdgeTokenResponse(requestID, stream, resp, logger)
		return
	}

	sendEdgeTokenResponse(requestID, stream, edgeTokenAnswer(ctx, apiResp, nodeID, logger), logger)
}

// edgeTokenAnswer accepts a token only from the tenant operating the node: the
// edge API it opens lists every tenant's streams and clients on that node. The
// identity behind any other token is not returned to the node.
func edgeTokenAnswer(ctx context.Context, token *commodorepb.ValidateAPITokenResponse, nodeID string, logger logging.Logger) *ipcpb.ValidateEdgeTokenResponse {
	refused := &ipcpb.ValidateEdgeTokenResponse{Valid: false}
	if !token.GetValid() || strings.TrimSpace(token.GetTenantId()) == "" || getNodeOwnerFn == nil {
		return refused
	}
	owner, err := getNodeOwnerFn(ctx, nodeID)
	if err != nil {
		logger.WithError(err).WithField("node_id", nodeID).Warn("Refusing edge API token: the node's operator could not be read")
		return refused
	}
	if owner.GetOwnerTenantId() != token.GetTenantId() {
		logger.WithField("node_id", nodeID).Warn("Refusing edge API token: its tenant does not operate the node")
		return refused
	}
	return &ipcpb.ValidateEdgeTokenResponse{
		Valid: token.GetValid(), UserId: token.GetUserId(), TenantId: token.GetTenantId(),
		Role: token.GetRole(), Permissions: token.GetPermissions(),
	}
}

func sendEdgeTokenResponse(requestID string, stream ipcpb.HelmsmanControl_ConnectServer, resp *ipcpb.ValidateEdgeTokenResponse, logger logging.Logger) {
	msg := &ipcpb.ControlMessage{
		RequestId: requestID,
		SentAt:    timestamppb.Now(),
		Payload:   &ipcpb.ControlMessage_ValidateEdgeTokenResponse{ValidateEdgeTokenResponse: resp},
	}
	if err := stream.Send(msg); err != nil {
		logger.WithError(err).Warn("Failed to send edge token validation response")
	}
}

// processEdgeMistAdminSession relays a Mist-admin session validation
// request from Helmsman to Commodore. The connected nodeID is injected
// here so a token minted for one edge cannot be replayed against another.
func processEdgeMistAdminSession(requestID string, req *ipcpb.EdgeMistAdminSessionRequest, nodeID string, stream ipcpb.HelmsmanControl_ConnectServer, logger logging.Logger) {
	resp := &ipcpb.EdgeMistAdminSessionResponse{Valid: false}
	if req.GetToken() == "" || nodeID == "" || CommodoreClient == nil {
		sendEdgeMistAdminSessionResponse(requestID, stream, resp, logger)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	commResp, err := CommodoreClient.ValidateMistAdminSession(ctx, &commodorepb.ValidateMistAdminSessionRequest{
		Token:          req.GetToken(),
		ExpectedNodeId: nodeID,
	})
	if err != nil {
		logger.WithError(err).WithField("node_id", nodeID).
			Warn("Mist admin session validation failed at Commodore")
		sendEdgeMistAdminSessionResponse(requestID, stream, resp, logger)
		return
	}

	resp.Valid = commResp.GetValid()
	resp.UserId = commResp.GetUserId()
	resp.TenantId = commResp.GetTenantId()
	resp.Role = commResp.GetRole()
	resp.NodeId = commResp.GetNodeId()
	resp.ClusterId = commResp.GetClusterId()
	resp.ExpiresAt = commResp.GetExpiresAt()

	sendEdgeMistAdminSessionResponse(requestID, stream, resp, logger)
}

func sendEdgeMistAdminSessionResponse(requestID string, stream ipcpb.HelmsmanControl_ConnectServer, resp *ipcpb.EdgeMistAdminSessionResponse, logger logging.Logger) {
	msg := &ipcpb.ControlMessage{
		RequestId: requestID,
		SentAt:    timestamppb.Now(),
		Payload:   &ipcpb.ControlMessage_EdgeMistAdminSessionResponse{EdgeMistAdminSessionResponse: resp},
	}
	if err := stream.Send(msg); err != nil {
		logger.WithError(err).Warn("Failed to send mist admin session response")
	}
}

// processThumbnailUploadRequest resolves internal_name → stable ID, generates
// presigned PUT URLs for each thumbnail file, and sends them back to Helmsman.
// S3 keys use stable identifiers: stream_id (UUID) for live streams,
// artifact_hash (32-char hex) for artifacts. Never playback_id (rotatable).
// nodeProducesThumbnailResource reports whether nodeID is actually serving/producing the resource a thumbnail
// PUT would overwrite — the per-resource task authorization that keeps a merely tenant-entitled node from
// naming a resource it isn't running. FAIL CLOSED on every unproven case. Live: the node must be running the
// stream (in-memory stream instances). Artifacts (vod/dvr/processing): it must hold a non-orphaned copy OR be
// the artifact's assigned processing node (the copy may not be registered yet during processing). A DVR chapter
// finalization runs as processing+{chapter playback hash} without a processing_jobs row, so its assigned node is
// the chapter's finalize_node_id while the chapter is finalizing.
// A failed lookup returns its error so the caller can tell it apart from a denial.
func nodeProducesThumbnailResource(ctx context.Context, nodeID string, kind streamident.Kind, isLive bool, streamInternalName, resourceKey, tenantID string) (bool, error) {
	if strings.TrimSpace(nodeID) == "" || strings.TrimSpace(resourceKey) == "" || strings.TrimSpace(tenantID) == "" {
		return false, nil
	}
	if isLive {
		_, ok := state.DefaultManager().GetStreamInstances(streamInternalName)[nodeID]
		return ok, nil
	}
	switch kind {
	case streamident.KindArtifactVOD, streamident.KindArtifactDVR, streamident.KindArtifactProcessing:
		conn := backgroundDB()
		if conn == nil {
			return false, errors.New("foghorn database not configured")
		}
		// TENANT-SCOPED so a hash collision across tenants can't cross-authorize. A serving node must hold a
		// COMPLETE, non-orphaned copy; a processing node must be the artifact's assigned processor or the
		// finalizing chapter's finalize node. All are scoped to the resolved tenant.
		ok, err := foghorndb.New(conn).ThumbnailResourceProducedByNode(ctx, foghorndb.ThumbnailResourceProducedByNodeParams{ArtifactHash: resourceKey, NodeID: nodeID, TenantID: tenantID})
		if err != nil {
			return false, fmt.Errorf("check thumbnail producer for %s on %s: %w", resourceKey, nodeID, err)
		}
		return ok.Valid && ok.Bool, nil
	default:
		return false, nil
	}
}

// thumbnailMintTimeout bounds the database work of one thumbnail mint: the producer check and the attempt claim. It is
// sized like the DVR ledger exchange so a routine multi-second database write stall delays the upload instead of
// dropping it.
const thumbnailMintTimeout = 20 * time.Second

func processThumbnailUploadRequest(requestID string, req *ipcpb.ThumbnailUploadRequest, nodeID string, connProtocolVersion int32, stream ipcpb.HelmsmanControl_ConnectServer, logger logging.Logger) {
	internalName := req.GetInternalName()
	filePaths := req.GetFilePaths()

	logger.WithFields(logging.Fields{
		"internal_name": internalName,
		"file_count":    len(filePaths),
		"node_id":       nodeID,
	}).Info("Processing thumbnail upload request")

	// Strict protocol gate (fail closed, no legacy path): only a sidecar that declares the staged-thumbnail
	// protocol uploads to the per-attempt staging keys and echoes the attempt id at completion. A sidecar below
	// it could neither be verified nor bound to the publication CAS, so it gets NO mint.
	if !ControlFeaturesForProtocol(connProtocolVersion).StagedThumbnail {
		logger.WithFields(logging.Fields{
			"internal_name":    internalName,
			"node_id":          nodeID,
			"protocol_version": connProtocolVersion,
		}).Warn("Thumbnail upload denied: sidecar control-protocol version below staged-thumbnail minimum")
		return
	}

	// No Chandler capability handshake: thumbnails are served from a DETERMINISTIC static key, so publication does not
	// depend on Chandler being reachable/ready. The bytes land safely and serving resumes when Chandler returns
	// (docs/architecture/thumbnails.md). Foghorn/Chandler backend agreement is enforced at deploy by the CLI.

	// Note: s3Client nil-check moved to inside the StorageMintLocal branch
	// so a self-host pool with no local S3 can still federate to platform
	// storage when the resolver picks that path.

	// Resolve internal_name → stable S3 key identifier + cluster context
	// for the storage resolver. Mist runtime prefix routes; bare name is
	// the lookup key for both push-live (rare; bare lives only briefly
	// before sidecar reports live+<x>) and mist-native sources.
	var (
		thumbnailKey       string
		thumbTenantID      string
		thumbOriginCluster string
		isLive             bool
		streamInternalName string
	)
	parsed := streamident.Parse(internalName)
	bareName := parsed.Concrete
	bareMistNative := false
	var resolvedStreamID, resolvedTenantID, resolvedOriginCluster string
	if parsed.Kind == streamident.KindBare {
		// Registry fast path: warm-cache mist-native admission saves a
		// Commodore round-trip per thumbnail batch.
		if StreamRegistryInstance != nil {
			if entry, err := StreamRegistryInstance.ResolveSourceByInternalName(context.Background(), bareName); err == nil && entry.IngestMode == IngestMistNative {
				bareMistNative = true
				resolvedStreamID = entry.StreamID
				resolvedTenantID = entry.TenantID
				resolvedOriginCluster = entry.OriginClusterID
			}
		}
		if !bareMistNative && CommodoreClient != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			// Identifier-only read: declare no cluster (see resolveRoutingStreamIdentity).
			resp, err := CommodoreClient.ResolveStreamContext(ctx, "", "", bareName, "")
			cancel()
			if err == nil && resp != nil && resp.GetAdmitted() && resp.GetIngestMode() == "mist_native" {
				bareMistNative = true
				resolvedStreamID = resp.GetStreamId()
				resolvedTenantID = resp.GetTenantId()
				resolvedOriginCluster = resp.GetOriginClusterId()
			}
		}
	}
	switch {
	case parsed.Kind == streamident.KindSourceLive || bareMistNative:
		isLive = true
		streamInternalName = bareName
		// Identity facade layers in-memory state (StreamID + TenantID from
		// PUSH_REWRITE) over the registry/Commodore (origin cluster, which
		// state never carries). The bare-native pre-resolution above
		// already warmed the registry for mist-native names.
		if resolver := identity.Default(); resolver != nil {
			rctx, rcancel := context.WithTimeout(context.Background(), 3*time.Second)
			id, resolveErr := resolver.ResolveStream(rctx, bareName)
			rcancel()
			if resolveErr == nil {
				thumbnailKey = id.StreamID
				thumbTenantID = id.TenantID
				thumbOriginCluster = id.OriginClusterID
			}
		}
		// Merge in the bare-native pre-resolution for any field the facade
		// could not attribute.
		if thumbnailKey == "" {
			thumbnailKey = resolvedStreamID
		}
		if thumbTenantID == "" {
			thumbTenantID = resolvedTenantID
		}
		if thumbOriginCluster == "" {
			thumbOriginCluster = resolvedOriginCluster
		}
		if thumbnailKey == "" {
			logger.WithFields(logging.Fields{
				"stream_name":   internalName,
				"internal_name": bareName,
			}).Warn("Could not resolve internal_name to stream_id for thumbnail upload")
			return
		}
		// Heal the in-memory union so the next consumer's state fast path
		// hits without a registry/Commodore round-trip.
		state.DefaultManager().SetStreamStreamID(bareName, thumbnailKey)
		logger.WithFields(logging.Fields{
			"stream_name":   internalName,
			"internal_name": bareName,
			"stream_id":     thumbnailKey,
		}).Info("Resolved live/mist_native stream_id for thumbnail S3 key")
	case parsed.Kind == streamident.KindArtifactVOD:
		conn := backgroundDB()
		if conn == nil {
			logger.Warn("DB not available for artifact hash resolution")
			return
		}
		// VOD+: also pull tenant_id and the artifact's origin cluster, which owns
		// its durable storage. Caller's stream state has no VOD context so the
		// artifact row is the only source.
		row, err := foghorndb.New(conn).ResolveThumbnailVODArtifact(context.Background(), sql.NullString{String: bareName, Valid: true})
		if err != nil {
			logger.WithFields(logging.Fields{
				"stream_name":   internalName,
				"internal_name": bareName,
			}).Warn("Could not resolve internal_name to artifact_hash for thumbnail upload")
			return
		}
		artifactHash, tenantID, authoritativeCluster := row.ArtifactHash, sql.NullString{String: row.TenantID, Valid: row.TenantID != ""}, row.ClusterID
		thumbnailKey = artifactHash
		if tenantID.Valid {
			thumbTenantID = tenantID.String
		}
		if authoritativeCluster.Valid {
			thumbOriginCluster = authoritativeCluster.String
		}
		logger.WithFields(logging.Fields{
			"stream_name":   internalName,
			"internal_name": bareName,
			"artifact_hash": thumbnailKey,
		}).Info("Resolved artifact hash for thumbnail S3 key")
	case parsed.Kind == streamident.KindArtifactProcessing:
		conn := backgroundDB()
		if conn == nil {
			logger.Warn("DB not available for processing thumbnail resolution")
			return
		}
		token := parsed.Concrete
		row, err := foghorndb.New(conn).ResolveThumbnailProcessingArtifact(context.Background(), token)
		if err != nil {
			logger.WithFields(logging.Fields{
				"stream_name":   internalName,
				"artifact_hash": token,
				"error":         err,
			}).Warn("Could not resolve processing+ stream to artifact_hash for thumbnail upload")
			return
		}
		tenantID := sql.NullString{String: row.TenantID, Valid: row.TenantID != ""}
		authoritativeCluster := sql.NullString{String: row.ClusterID, Valid: row.ClusterID != ""}
		artifactType := row.ArtifactType
		thumbnailKey = token
		if tenantID.Valid {
			thumbTenantID = tenantID.String
		}
		if authoritativeCluster.Valid {
			thumbOriginCluster = authoritativeCluster.String
		}
		logger.WithFields(logging.Fields{
			"stream_name":     internalName,
			"artifact_hash":   thumbnailKey,
			"artifact_type":   artifactType,
			"storage_cluster": thumbOriginCluster,
		}).Info("Resolved processing artifact hash for thumbnail S3 key")
	case parsed.Kind == streamident.KindArtifactDVR:
		conn := backgroundDB()
		if conn == nil {
			logger.Warn("DB not available for DVR thumbnail resolution")
			return
		}
		token := parsed.Concrete
		target, err := resolveDVRThumbnailTarget(context.Background(), conn, token)
		if err != nil {
			logger.WithFields(logging.Fields{
				"stream_name": internalName,
				"dvr_token":   token,
			}).Warn("Could not resolve dvr+ stream to artifact_hash for thumbnail upload")
			return
		}
		thumbnailKey = target.artifactHash
		if target.tenantID.Valid {
			thumbTenantID = target.tenantID.String
		}
		if target.authoritativeCluster.Valid {
			thumbOriginCluster = target.authoritativeCluster.String
		}
		logger.WithFields(logging.Fields{
			"stream_name":   internalName,
			"dvr_token":     token,
			"artifact_hash": thumbnailKey,
		}).Info("Resolved DVR artifact hash for thumbnail S3 key")
	default:
		logger.WithField("internal_name", internalName).Warn("Thumbnail upload from unrecognised stream prefix; expected live+, mist_native bare name, vod+, processing+, or dvr+")
		return
	}

	// Authorize the reporting node for the resolved tenant BEFORE minting any overwrite-capable PUT URL: a node
	// not entitled to this tenant must not obtain write URLs for its fixed-key thumbnail objects merely by
	// naming a stream/artifact it does not own (same authority model as relay resolve, nodeMayServeTenant).
	// Fail closed: an unresolved (empty) tenant is denied.
	if !nodeMayServeTenant(nodeID, thumbTenantID) {
		logger.WithFields(logging.Fields{
			"internal_name": internalName,
			"tenant_id":     thumbTenantID,
			"node_id":       nodeID,
		}).Warn("Thumbnail upload denied: reporting node is not authorized for the resolved tenant")
		return
	}

	// Beyond tenant authority, require the reporting node to actually PRODUCE the named resource: a fixed-key,
	// overwrite-capable PUT must not be mintable by a tenant-entitled node (e.g. a tenantless platform-shared
	// edge) merely for NAMING a resource it is not serving/processing. Live: the node must be running the
	// stream; artifacts: it must hold a complete copy (serving) or be its assigned processing node. Fail closed.
	// One budget covers the database work from here to the attempt claim, sized to ride out a multi-second write stall.
	mintCtx, mintCancel := context.WithTimeout(context.Background(), thumbnailMintTimeout)
	defer mintCancel()
	produces, produceErr := nodeProducesThumbnailResource(mintCtx, nodeID, parsed.Kind, isLive, streamInternalName, thumbnailKey, thumbTenantID)
	if produceErr != nil {
		logger.WithError(produceErr).WithFields(logging.Fields{
			"internal_name": internalName,
			"thumbnail_key": thumbnailKey,
			"node_id":       nodeID,
		}).Warn("Thumbnail upload dropped: could not check whether the reporting node produces the named resource")
		return
	}
	if !produces {
		logger.WithFields(logging.Fields{
			"internal_name": internalName,
			"thumbnail_key": thumbnailKey,
			"node_id":       nodeID,
		}).Warn("Thumbnail upload denied: reporting node does not serve/produce the named resource")
		return
	}

	// Resolve the storage destination. LIVE thumbnails are EPHEMERAL derivatives served from the INGEST cell while the
	// stream is live — Commodore builds their URL from active_ingest_cluster_id, so they are stored on THIS (ingest)
	// cell. ARTIFACT thumbnails are durable and land on the artifact's ORIGIN cluster, like the artifact's bytes
	// (recorded as thumbnail_serving_cluster_id).
	var storageCluster string
	var mintMode storage.StorageMintMode
	if isLive {
		storageCluster, mintMode = localClusterID, storage.StorageMintLocal
	} else {
		storageCluster, mintMode = resolveThumbnailStorageCluster(context.Background(), thumbTenantID, thumbOriginCluster)
	}
	if mintMode == storage.StorageUnavailable {
		logger.WithFields(logging.Fields{
			"internal_name":  internalName,
			"tenant_id":      thumbTenantID,
			"origin_cluster": thumbOriginCluster,
		}).Warn("Storage resolver returned unavailable for thumbnail upload — dropping")
		return
	}
	// The producing node sits in the origin cell, so the origin resolves to this cell's local backing. A federated
	// verdict means the origin's storage is not this cell's backend; completion verifies + promotes only through the
	// LOCAL S3 client, so this cell cannot publish into it and does not mint.
	if mintMode == storage.StorageMintViaFederation {
		logger.WithFields(logging.Fields{
			"internal_name":   internalName,
			"tenant_id":       thumbTenantID,
			"origin_cluster":  thumbOriginCluster,
			"storage_cluster": storageCluster,
			"node_id":         nodeID,
		}).Warn("Artifact thumbnail origin storage is not this cell's backend — dropping produced bytes")
		return
	}

	allowedThumbnailFiles := map[string]bool{
		"poster.jpg": true,
		"sprite.jpg": true,
		"sprite.vtt": true,
	}
	// Dedupe to the allowlisted files this batch will publish, keeping the first local path per file.
	type thumbFileTarget struct{ fileName, localPath string }
	var targets []thumbFileTarget
	seenFile := map[string]bool{}
	for _, fp := range filePaths {
		fileName := filepath.Base(fp)
		if !allowedThumbnailFiles[fileName] {
			logger.WithField("file_name", fileName).Warn("Rejected thumbnail filename not in allowlist")
			continue
		}
		if seenFile[fileName] {
			continue
		}
		seenFile[fileName] = true
		targets = append(targets, thumbFileTarget{fileName: fileName, localPath: fp})
	}
	if len(targets) == 0 {
		logger.Warn("No allowlisted thumbnail files in upload request")
		return
	}

	// REGISTER-BEFORE-MINT (live only): a live stream's thumbnails are minted on THIS ingest cell's own per-cell
	// Foghorn database, so deletion cleanup can only reach them if this cell is durably recorded as a serving cell
	// FIRST. The registration is fenced by deleted_at IS NULL, so it serializes with DeleteStream on the stream row:
	// register wins → the cell is in the deletion's cleanup fan-out; deletion wins → the fence refuses and we drop here
	// rather than mint an object no cleanup will reach. thumbnailKey is the live stream's Commodore UUID.
	if isLive && !liveThumbnailMintMayProceed(thumbnailKey, thumbTenantID, localClusterID, logger) {
		return
	}

	// Mint the server-owned attempt and persist the assignment + per-file STAGING object rows BEFORE handing
	// any presigned URL. The node uploads to per-attempt staging keys and echoes attempt_id at completion, so
	// the completion binds a Foghorn-ASSIGNED operation. Fail closed on a crypto/rand or claim failure.
	attemptID := mintAttemptID()
	if attemptID == "" {
		logger.Error("Failed to mint thumbnail attempt id; dropping")
		return
	}
	fileNames := make([]string, 0, len(targets))
	for _, t := range targets {
		fileNames = append(fileNames, t.fileName)
	}
	// Presigned-upload lifetime. This same constant bounds the deletion delayed-sweep window (DeterministicCopyWindow),
	// so a PUT issued just before a deletion cannot land after cleanup finalized and strand an object.
	expiry := thumbnailUploadTTL
	// backend evidence (I2): the mint only reaches here for a StorageMintLocal destination (Unavailable + remote
	// federation are dropped above), so ClaimThumbnailAttempt records durable_backend_local from that invariant —
	// cleanup then routes the sweep local even when the origin cluster is a locally-backed ALIAS.
	claimStarted := time.Now()
	laneWait := thumbnailMintTimeout
	if isLive {
		laneWait = liveThumbnailMintLaneWait
	}
	var claim ThumbnailClaimOutcome
	claimErr := inThumbnailLane(mintCtx, isLive, laneWait, func(dbh *sql.DB) (err error) {
		claim, err = ClaimThumbnailAttemptOutcome(mintCtx, dbh, attemptID, thumbTenantID, thumbnailKey, nodeID, storageCluster, fileNames, time.Now().Add(expiry))
		return err
	})
	claimFields := logging.Fields{
		"internal_name": internalName,
		"thumbnail_key": thumbnailKey,
		"attempt_id":    attemptID,
		"outcome":       claim.String(),
	}
	switch {
	case claimErr != nil:
		claimFields["elapsed_ms"] = time.Since(claimStarted).Milliseconds()
		logger.WithError(claimErr).WithFields(claimFields).Warn("Failed to record thumbnail attempt; dropping upload (nothing was assigned)")
		return
	case claim == ThumbnailClaimParentTerminal, claim == ThumbnailClaimAssetTombstoned:
		// The stream or artifact is being deleted. A live mint reached the claim because the serving-cell
		// registration is cached; forgetting it makes the next mint re-register, which the deletion refuses.
		if isLive {
			thumbnailRegistrationCache.Delete(thumbnailKey)
		}
		logger.WithFields(claimFields).Info("Thumbnail upload dropped: the stream or artifact is being deleted")
		return
	case claim != ThumbnailClaimed:
		claimFields["tenant_id"] = thumbTenantID
		claimFields["node_id"] = nodeID
		claimFields["storage_cluster"] = storageCluster
		claimFields["file_count"] = len(fileNames)
		logger.WithFields(claimFields).Warn("Thumbnail claim refused: assignment identity incomplete; dropping upload")
		return
	}

	resp := &ipcpb.ThumbnailUploadResponse{
		ThumbnailKey: thumbnailKey,
		AttemptId:    attemptID,
		Uploads:      make([]*ipcpb.ThumbnailUploadResponse_PresignedUpload, 0, len(targets)),
	}

	switch mintMode {
	case storage.StorageMintViaFederation:
		// Unreachable: federated destinations are rejected above (fail closed) because completion can only
		// verify/promote locally. Guard defensively so a future resolver change can never silently hand out
		// remote staging URLs that strand.
		logger.WithField("storage_cluster", storageCluster).Error("Federated thumbnail mint reached the mint switch; dropping (must be rejected before claim)")
		return

	default: // StorageMintLocal
		if s3Client == nil {
			logger.Warn("S3 client not configured, ignoring thumbnail upload request")
			return
		}
		// ALL-OR-NOTHING: prepare a presigned URL for EVERY object; a single failure fails the whole attempt so
		// the node never receives a partial assignment (which the completion could never fully verify).
		for _, t := range targets {
			stagingKey := ThumbnailStagingKey(thumbnailKey, attemptID, t.fileName)
			presignedURL, err := s3Client.GeneratePresignedPUT(stagingKey, expiry)
			if err != nil {
				logger.WithFields(logging.Fields{"file_name": t.fileName, "s3_key": stagingKey, "error": err}).
					Error("Failed to presign a thumbnail object; failing the whole attempt (no partial assignment)")
				failCtx, failCancel := context.WithTimeout(context.Background(), 5*time.Second)
				if fErr := inThumbnailLane(failCtx, isLive, 5*time.Second, func(dbh *sql.DB) error { return FailThumbnailAttempt(failCtx, dbh, attemptID) }); fErr != nil {
					logger.WithError(fErr).WithField("attempt_id", attemptID).Warn("Failed to fail thumbnail attempt after presign error; recovery will sweep on lease expiry")
				}
				failCancel()
				return
			}
			resp.Uploads = append(resp.Uploads, &ipcpb.ThumbnailUploadResponse_PresignedUpload{
				FileName:     t.fileName,
				PresignedUrl: presignedURL,
				S3Key:        stagingKey,
				LocalPath:    t.localPath,
			})
		}
	}

	if len(resp.Uploads) != len(targets) {
		logger.Warn("Not every thumbnail object was presigned; not dispatching a partial assignment")
		return
	}

	msg := &ipcpb.ControlMessage{
		RequestId: requestID,
		SentAt:    timestamppb.Now(),
		Payload:   &ipcpb.ControlMessage_ThumbnailUploadResponse{ThumbnailUploadResponse: resp},
	}
	if err := stream.Send(msg); err != nil {
		logger.WithError(err).Error("Failed to send thumbnail upload response")
	}
}

// processThumbnailUploaded handles the confirmation after Helmsman uploads a thumbnail attempt's files to their
// per-attempt STAGING keys. It binds the confirmation to the server-minted assignment (echoed attempt_id),
// HEAD-verifies + promotes each staged object to its IMMUTABLE version key, then flips the tenant-scoped active
// pointer via the guarded CAS. There is no legacy fixed-key completion: a confirm without an attempt id is
// dropped.
func processThumbnailUploaded(req *ipcpb.ThumbnailUploaded, nodeID string, logger logging.Logger) {
	attemptID := req.GetAttemptId()
	if strings.TrimSpace(attemptID) == "" {
		logger.WithField("thumbnail_key", req.GetThumbnailKey()).
			Warn("Thumbnail confirm without attempt_id; dropping (staged publication requires the server-minted attempt)")
		return
	}
	completeThumbnailPublication(context.Background(), attemptID, req.GetThumbnailKey(), nodeID, logger)
}

// completeThumbnailPublication drives one attempt from verified staging to a published active pointer. Every
// non-terminal exit leaves the attempt for the recovery reconciler (a transient S3/DB error is retried; a
// missing staged object is swept after expiry) — it never publishes a partial or unverified set.
func completeThumbnailPublication(ctx context.Context, attemptID, echoedKey, nodeID string, logger logging.Logger) {
	ctx, cancel := context.WithTimeout(ctx, thumbnailCompletionDeadline)
	defer cancel()
	var (
		a     ThumbnailAssignment
		objs  []ThumbnailObject
		found bool
	)
	err := inThumbnailLane(ctx, isLiveThumbnailKey(echoedKey), thumbnailCompletionDeadline, func(dbh *sql.DB) (err error) {
		a, objs, found, err = LoadThumbnailAttempt(ctx, dbh, attemptID)
		return err
	})
	if err != nil {
		logger.WithError(err).WithField("attempt_id", attemptID).Warn("Thumbnail completion: load attempt failed; leaving for recovery")
		return
	}
	if !found {
		logger.WithField("attempt_id", attemptID).Warn("Thumbnail completion: unknown or expired-swept attempt; dropping")
		return
	}
	// Bind the confirmation to the ASSIGNED node + asset — a node must not complete another node's attempt, and
	// the echoed key must match the assignment. Fail closed on mismatch.
	if a.NodeID != nodeID {
		logger.WithFields(logging.Fields{"attempt_id": attemptID, "assigned_node": a.NodeID, "reporting_node": nodeID}).
			Warn("Thumbnail completion: reporting node is not the assigned node; dropping")
		return
	}
	if strings.TrimSpace(echoedKey) != "" && echoedKey != a.AssetKey {
		logger.WithFields(logging.Fields{"attempt_id": attemptID, "assignment_asset": a.AssetKey, "echoed_key": echoedKey}).
			Warn("Thumbnail completion: echoed thumbnail_key does not match the assignment; dropping")
		return
	}
	switch a.Status {
	case "published":
		return // idempotent: a duplicate confirm for an already-published attempt is a no-op
	case "failed":
		logger.WithField("attempt_id", attemptID).Warn("Thumbnail completion: attempt already failed; dropping")
		return
	}
	finishThumbnailPublication(ctx, isLiveThumbnailKey(a.AssetKey), a, objs, nodeID, logger)
}

// finishThumbnailPublication runs the S3 verify -> promote -> publish core for an already-loaded, non-terminal
// attempt: it fences on lease expiry and the parent tombstone, HEAD-verifies + promotes every staged object to
// its immutable version key, then flips the active pointer and runs the best-effort side effects. Shared by the
// node completion and the recovery reconciler (which re-drives a completion whose ThumbnailUploaded was lost, so
// a one-shot VOD thumbnail is not permanently orphaned). nodeID is only best-effort has_thumbnails backfill
// attribution; the publication itself is bound to the server-minted attempt id. live runs the database steps in the
// live lane; recovery is background work even for a live stream's attempt.
func finishThumbnailPublication(ctx context.Context, live bool, a ThumbnailAssignment, objs []ThumbnailObject, nodeID string, logger logging.Logger) {
	attemptID := a.AttemptID
	// BOUND the S3 verify/promote/settle work to well under the candidate-cleanup grace (thumbnailCompletionDeadline
	// << thumbnailCandidateCleanupGrace). This does NOT prove the object store cannot land a CopyObject after our
	// context is cancelled — a provider may still complete it server-side — so it is not an absolute fence. What it
	// DOES do: (1) callers pass context.Background(), so without a bound a single stuck op could run for hours; the
	// bound aborts it and leaves the attempt for recovery, and (2) the residual risk is only a per-token ORPHAN
	// (`v/{token}/…` is private to this completion, so a stale late copy can never overwrite the live winner — no
	// data corruption). Such an orphan is reclaimed by the grace-delayed candidate cleanup, and the reconciler's
	// prefix-delete on asset deletion is the backstop. Corruption-safe; leak-bounded, not leak-proof.
	ctx, cancel := context.WithTimeout(ctx, thumbnailCompletionDeadline)
	defer cancel()
	// EXPIRY FENCE: refuse to complete an attempt past its lease. It stays in a recovery-eligible state, so the
	// reconciler fails + sweeps it. Because recovery only fails EXPIRED attempts, a non-expired attempt promoted
	// below can never be concurrently failed — closing the promote-vs-fail leak for the common path.
	if !a.Expiry.After(time.Now()) {
		logger.WithField("attempt_id", attemptID).Warn("Thumbnail completion: attempt lease expired; dropping (recovery will fail it)")
		return
	}
	var candidateKeys []string
	var publishToken string
	if laneErr := inThumbnailLane(ctx, live, thumbnailCompletionDeadline, func(dbh *sql.DB) error {
		candidateKeys, publishToken = beginThumbnailPromotion(ctx, dbh, a, objs, logger)
		return nil
	}); laneErr != nil {
		logger.WithError(laneErr).WithField("attempt_id", attemptID).Warn("Thumbnail completion: no database slot in time; leaving for recovery")
		return
	}
	if publishToken == "" {
		return
	}

	// Verify + promote EVERY object to its per-token CANDIDATE key (`v/{token}/…`). All must succeed to publish — a
	// missing/empty staged object or a transient error returns and leaves the attempt for retry/sweep (no partial
	// publish). No leak-cleanup is needed on any exit below: this holder's candidate keys were enqueued for deletion
	// BEFORE the first promote, so a loss/failure/crash here leaves them queued and the StagingCleanupJob reclaims
	// them; the winning completion de-registers exactly these keys inside its publish CAS. Because the candidate
	// segment is the holder's private token, a stale holder can only ever write (and later have cleaned) its OWN
	// objects — it can never overwrite or dequeue the winner's.
	// Each HEAD and CopyObject runs under its own bounded, retried attempt (thumbnailObjectStore), so a stalled request
	// is abandoned and retried instead of spending the whole completion deadline.
	verified := make([]ThumbnailObject, 0, len(objs))
	projected := make([]ThumbnailObject, 0, len(objs))
	for _, o := range objs {
		headStarted := time.Now()
		exists, size, etag, hErr := headThumbnailObject(ctx, s3Client, o.StagingKey, logger)
		if hErr != nil {
			logger.WithError(hErr).WithFields(logging.Fields{"attempt_id": attemptID, "staging_key": o.StagingKey, "elapsed_ms": time.Since(headStarted).Milliseconds()}).
				Warn("Thumbnail completion: staging HEAD failed; leaving for retry")
			return
		}
		if !exists || size <= 0 || strings.TrimSpace(etag) == "" {
			logger.WithFields(logging.Fields{"attempt_id": attemptID, "staging_key": o.StagingKey, "exists": exists, "size": size}).
				Warn("Thumbnail completion: staged object missing/empty; leaving for recovery")
			return
		}
		promoteStarted := time.Now()
		versionKey, versionETag, pErr := promoteThumbnailCandidate(ctx, s3Client, o.StagingKey, a.AssetKey, publishToken, o.FileName, etag, logger)
		if pErr != nil {
			logger.WithError(pErr).WithFields(logging.Fields{"attempt_id": attemptID, "version_key": versionKey, "elapsed_ms": time.Since(promoteStarted).Milliseconds()}).
				Warn("Thumbnail completion: promote to candidate key failed; leaving for retry")
			return
		}
		// The verified object is the candidate this completion just wrote, so its own ETag from the copy result is
		// recorded and the projection copies it under that ETag without another HEAD. A provider that omits it from
		// the copy result leaves the staging ETag recorded; a projection copy refused on that ETag HEADs the
		// candidate instead.
		recordedETag := etag
		if strings.TrimSpace(versionETag) != "" {
			recordedETag = versionETag
		}
		verified = append(verified, ThumbnailObject{FileName: o.FileName, VersionKey: versionKey, ETag: recordedETag, SizeBytes: size})
		projected = append(projected, ThumbnailObject{FileName: o.FileName, VersionKey: versionKey, ETag: strings.TrimSpace(versionETag)})
	}

	activated := false
	if laneErr := inThumbnailLane(ctx, live, thumbnailCompletionDeadline, func(dbh *sql.DB) error {
		activated = publishPromotedThumbnail(ctx, dbh, attemptID, a.AssetKey, publishToken, verified, candidateKeys, logger)
		return nil
	}); laneErr != nil {
		logger.WithError(laneErr).WithField("attempt_id", attemptID).Warn("Thumbnail completion: no database slot in time; leaving for recovery")
		return
	}

	// The staging-cleanup enqueue is committed ATOMICALLY with the pointer CAS inside PublishThumbnailAttempt (so a
	// crash after the CAS can never skip it). has_thumbnails is deferred to the fenced projection below. Here we run
	// the winner's projection + best-effort side effects: the origin-cluster backfill / Commodore projection (via
	// markArtifactHasThumbnails, idempotent) and the Chandler cache invalidation (Chandler otherwise self-heals via
	// its short object-cache TTL). A loser that didn't activate leaves the live version's side effects untouched.
	if activated {
		fileNames := make([]string, 0, len(objs))
		for _, o := range objs {
			fileNames = append(fileNames, o.FileName)
		}
		// DURABLE PROJECTION (winner only), EVENTUAL. The publish CAS marked the attempt 'published' but left it
		// UNPROJECTED. Its transaction checked, under the per-asset lock, everything the projection's CLAIM checks, so
		// the winner goes straight on to COPY the winning version objects to the DETERMINISTIC served keys
		// (thumbnails/{asset}/{file}) OUTSIDE any lock, then CAS-SETTLES: it stamps projected + exposes has_thumbnails
		// only for the still-active winner and arms a one-shot reassert. A PostgreSQL lock cannot strictly serialize the
		// S3 copy (its destination write is unconditional and an accepted copy can complete after the context is
		// cancelled), so a loser's straggler overwrite is corrected by the winner's reassert (and a resurrection by the
		// delayed delete sweep) when it lands within the copy window — the contract is eventual, with a straggler past
		// the assumed provider tail an accepted residual risk. See docs/architecture/thumbnails.md.
		if copyPublishedThumbnail(ctx, s3Client, a.AssetKey, projected, logger) {
			if mErr := inThumbnailLane(ctx, live, thumbnailCompletionDeadline, func(dbh *sql.DB) error {
				marked, hasArtifact, err := settleThumbnailProjection(ctx, dbh, attemptID, a.AssetKey, a.TenantID, a.DestinationCluster)
				if marked && hasArtifact {
					// Node-authorized convergence: has_thumbnails is already flipped by the settle; this backfills a MISSING
					// (both-NULL) artifact origin cluster from the reporting node's own cluster — legitimate provenance for a
					// produced upload. It does NOT stamp the thumbnail's STORAGE destination onto origin (that would corrupt
					// provenance).
					markArtifactHasThumbnails(a.AssetKey, nodeID, logger)
				}
				return err
			}); mErr != nil {
				logger.WithError(mErr).WithField("attempt_id", attemptID).Warn("Thumbnail projection failed; leaving unprojected for recovery")
			}
		}
		// Chandler's invalidation evicts the deterministic thumbnails/{asset}/{file} key so the next request re-pulls
		// the freshly projected object. Best-effort (outside any tx) — Chandler self-heals via its cache TTL.
		invalidateChandlerThumbnailCache(a.AssetKey, fileNames, logger)
	}
}

// beginThumbnailPromotion runs the database steps that precede the first object copy of a completion: the
// parent-tombstone fence, the publication lease and the cleanup rows of the candidate keys. It returns the candidate
// keys and the lease token, or no token when the completion must stop.
func beginThumbnailPromotion(ctx context.Context, dbh *sql.DB, a ThumbnailAssignment, objs []ThumbnailObject, logger logging.Logger) (candidateKeys []string, publishToken string) {
	attemptID := a.AttemptID
	// PARENT-TOMBSTONE FENCE: never promote a thumbnail whose parent artifact is being purged. Purge marks the
	// artifact 'deleted' well before it sweeps (retention age), so a completion arriving after that must NOT
	// write new version objects into a prefix the purge will delete. Drop and enqueue the staged objects for
	// cleanup. Live streams (asset_key = stream_id) have no artifact row and are never affected.
	if deleted, tErr := parentArtifactTombstoned(ctx, dbh, a.AssetKey); tErr != nil {
		logger.WithError(tErr).WithField("attempt_id", attemptID).Warn("Thumbnail completion: parent-tombstone check failed; leaving attempt for recovery")
		return nil, ""
	} else if deleted {
		logger.WithFields(logging.Fields{"attempt_id": attemptID, "asset_key": a.AssetKey}).
			Info("Thumbnail completion: parent artifact is tombstoned; dropping and failing the attempt")
		failCtx, failCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if fErr := FailThumbnailAttempt(failCtx, dbh, attemptID); fErr != nil {
			logger.WithError(fErr).WithField("attempt_id", attemptID).Warn("Failed to fail tombstoned thumbnail attempt; recovery will sweep on lease expiry")
		}
		failCancel()
		return nil, ""
	}
	// PUBLICATION LEASE: acquire the single-flight fence BEFORE any S3 HEAD/promote. This makes the promotion of
	// this attempt's version objects single-flight (a concurrent completion of the same attempt cannot double-copy
	// and overwrite the immutable version key), and it blocks the recovery fail-sweep from expiring the attempt
	// while this promotion is in flight (FailExpiredThumbnailAttempts honors publish_leased_until). If we cannot acquire it —
	// another completion holds it, or the attempt is terminal/expired — leave it for that holder / recovery.
	token, lErr := AcquireThumbnailPublishLease(ctx, dbh, attemptID, 2*time.Minute)
	if lErr != nil {
		logger.WithError(lErr).WithField("attempt_id", attemptID).Warn("Thumbnail completion: acquire publication lease failed; leaving for recovery")
		return nil, ""
	}
	if token == "" {
		logger.WithField("attempt_id", attemptID).Debug("Thumbnail completion: publication lease held by another completion (or attempt terminal/expired); leaving")
		return nil, ""
	}
	if s3Client == nil {
		// Local verify/promote needs the S3 client. A federated destination (official cluster on another cell)
		// is not completed here — its staged objects live on another cell's S3, which this cell cannot verify.
		logger.WithField("attempt_id", attemptID).Warn("Thumbnail completion: no local S3 client; leaving attempt for recovery")
		return nil, ""
	}

	// RECORD CLEANUP BEFORE PROMOTION: enqueue this holder's per-token CANDIDATE keys (`v/{token}/…`) for deletion
	// BEFORE copying any bytes there. If this completion then loses (a peer re-acquired the lease), fails, or
	// crashes between promote and publish, its private candidate is already queued and the shared StagingCleanupJob
	// reclaims it. The WINNER de-registers exactly these keys inside its publish CAS (they become the live version),
	// so only a non-winning holder's candidate stays queued — and a stale holder's key is distinct per token, so it
	// can never dequeue or overwrite the winner's object.
	candidateKeys = make([]string, 0, len(objs)*thumbnailCandidateTries)
	for _, o := range objs {
		candidateKeys = append(candidateKeys, thumbnailCandidateKeys(a.AssetKey, token, o.FileName)...)
	}
	// GRACE-DELAYED so the shared cleanup worker cannot claim + settle the row before promotion creates the object
	// (a delete of the absent key would drop the row and orphan the promoted object). The winner de-registers these
	// keys inside its publish CAS well within the grace; a loser/crash fires after the grace, object present.
	if cErr := EnqueueThumbnailCleanupDeferred(ctx, dbh, candidateKeys, thumbnailCandidateCleanupGrace); cErr != nil {
		logger.WithError(cErr).WithField("attempt_id", attemptID).Warn("Thumbnail completion: pre-promotion candidate enqueue failed; leaving for recovery")
		return nil, ""
	}
	return candidateKeys, token
}

// publishPromotedThumbnail runs the database steps that follow the last object copy of a completion: it records the
// promoted objects, enters the publishing state and switches the active pointer. It returns true when the pointer now
// serves this attempt; every other outcome is logged and leaves the attempt for recovery.
func publishPromotedThumbnail(ctx context.Context, dbh *sql.DB, attemptID, assetKey, publishToken string, verified []ThumbnailObject, candidateKeys []string, logger logging.Logger) bool {
	moved, mErr := markThumbnailObjectsVerified(ctx, dbh, attemptID, verified, publishToken)
	if mErr != nil {
		logger.WithError(mErr).WithField("attempt_id", attemptID).Warn("Thumbnail completion: recording verified objects failed; leaving for recovery")
		return false
	}
	if !moved {
		// The assignment is no longer fenced under THIS token (a peer re-acquired the lease, it expired, or the
		// asset is gone). Our promoted candidate is our OWN private key — re-arm it due-now (object exists) for
		// prompt reclamation instead of waiting out the grace (which still reclaims it if this fails).
		if reErr := EnqueueThumbnailCleanup(ctx, dbh, candidateKeys); reErr != nil {
			logger.WithError(reErr).WithField("attempt_id", attemptID).Debug("Thumbnail completion: candidate re-arm failed; grace-delayed enqueue still reclaims")
		}
		logger.WithField("attempt_id", attemptID).Warn("Thumbnail completion: assignment no longer fenced under this lease; leaving for recovery")
		return false
	}

	// Enter the durable publishing state (token-fenced), then CAS the active pointer to this token's candidate. Any
	// non-winning exit leaves the candidate queued (enqueued pre-promotion) for reclamation — no cleanup here.
	entered, eErr := EnterThumbnailPublishingToken(ctx, dbh, attemptID, publishToken)
	if eErr != nil {
		logger.WithError(eErr).WithField("attempt_id", attemptID).Warn("Thumbnail completion: enter-publishing failed; leaving for retry")
		return false
	}
	if !entered {
		// Object exists but this holder cannot publish (concurrent completion / expiry / lost lease). Re-arm its
		// private candidate due-now for prompt reclamation (the grace-delayed enqueue still reclaims if this fails).
		if reErr := EnqueueThumbnailCleanup(ctx, dbh, candidateKeys); reErr != nil {
			logger.WithError(reErr).WithField("attempt_id", attemptID).Debug("Thumbnail completion: candidate re-arm failed; grace-delayed enqueue still reclaims")
		}
		logger.WithField("attempt_id", attemptID).Warn("Thumbnail completion: could not enter publishing (concurrent completion/expiry/lost lease); leaving for recovery")
		return false
	}
	activated, pErr := PublishThumbnailAttemptToken(ctx, dbh, attemptID, publishToken)
	if pErr != nil {
		logger.WithError(pErr).WithField("attempt_id", attemptID).Warn("Thumbnail completion: publish CAS failed; leaving for retry")
		return false
	}
	logger.WithFields(logging.Fields{"attempt_id": attemptID, "asset_key": assetKey, "token": publishToken, "activated": activated}).
		Info("Thumbnail attempt published")
	return activated
}

// copyThumbnailObjectsToDeterministic copies each object's VersionKey → its deterministic served key
// (thumbnails/{asset}/{file}). It is PURE S3 and runs OUTSIDE any transaction/lock (a PostgreSQL lock cannot serialize
// this network copy), between the CLAIM and SETTLE fences of projectAndMarkThumbnail. Every HEAD and CopyObject runs
// under its own bounded attempt (thumbnailObjectStore), and each served key admits this process's copies one at a
// time (deterministicCopies): a projection that a newer one replaced while it waited copies nothing. An object whose
// source ETag is already known (the completion's copy result, or the ETag recorded at verification) is copied under
// it without a HEAD; a copy the provider refuses on that ETag falls back to HEADing the source. The destination write
// is unconditional, so a stale straggler is possible; the winner's reassert + the delayed delete sweep converge it.
// Returns true iff EVERY object was copied (an empty or absent source, a superseded or timed-out copy, or a
// retry-exhausted transport error, returns false → the caller commits nothing and recovery re-drives).
func copyThumbnailObjectsToDeterministic(ctx context.Context, client S3ClientInterface, assetKey string, objs []ThumbnailObject, logger logging.Logger) bool {
	if client == nil {
		return false
	}
	allCopied := true
	for _, o := range objs {
		if strings.TrimSpace(o.VersionKey) == "" {
			allCopied = false // no source recorded yet → leave for recovery once verification has landed it
			continue
		}
		if !copyThumbnailObjectToDeterministic(ctx, client, assetKey, o, logger) {
			allCopied = false
		}
	}
	return allCopied
}

// copyThumbnailObjectToDeterministic copies one version object to its served key while holding that key's admission.
func copyThumbnailObjectToDeterministic(ctx context.Context, client S3ClientInterface, assetKey string, o ThumbnailObject, logger logging.Logger) bool {
	detKey := ThumbnailDeterministicKey(assetKey, o.FileName)
	started := time.Now()
	release, gErr := deterministicCopies.acquire(ctx, detKey)
	if gErr != nil {
		logger.WithError(gErr).WithFields(logging.Fields{"deterministic_key": detKey, "version_key": o.VersionKey, "elapsed_ms": time.Since(started).Milliseconds()}).
			Debug("Deterministic projection: not copied while another copy to the served key ran; leaving unprojected")
		return false
	}
	defer release()
	if known := strings.TrimSpace(o.ETag); known != "" {
		_, pErr := promoteThumbnailDeterministic(ctx, client, o.VersionKey, detKey, known, logger)
		if pErr == nil {
			return true
		}
		if storage.IsRetryableS3Error(pErr) || ctx.Err() != nil {
			logger.WithError(pErr).WithFields(logging.Fields{"deterministic_key": detKey, "elapsed_ms": time.Since(started).Milliseconds()}).
				Warn("Deterministic thumbnail projection failed; leaving unprojected for recovery to re-drive")
			return false
		}
		logger.WithError(pErr).WithField("version_key", o.VersionKey).
			Debug("Deterministic projection: copy refused on the known source ETag; re-reading the source")
	}
	exists, _, etag, hErr := headThumbnailObject(ctx, client, o.VersionKey, logger)
	if hErr != nil {
		logger.WithError(hErr).WithFields(logging.Fields{"version_key": o.VersionKey, "elapsed_ms": time.Since(started).Milliseconds()}).
			Warn("Deterministic thumbnail projection: source HEAD failed after retries; leaving unprojected for recovery to re-drive")
		return false
	}
	if !exists || strings.TrimSpace(etag) == "" {
		logger.WithField("version_key", o.VersionKey).Debug("Deterministic projection: source version object not present yet; leaving unprojected")
		return false
	}
	if _, pErr := promoteThumbnailDeterministic(ctx, client, o.VersionKey, detKey, etag, logger); pErr != nil {
		logger.WithError(pErr).WithFields(logging.Fields{"deterministic_key": detKey, "elapsed_ms": time.Since(started).Milliseconds()}).
			Warn("Deterministic thumbnail projection failed; leaving unprojected for recovery to re-drive")
		return false
	}
	return true
}

// ReprojectPublishedThumbnailAttempt is the recovery re-drive for a published-but-unprojected attempt: it loads the
// attempt — whose objects carry their DB-persisted version_key (written at verification) — and runs the fenced
// project+mark. Returns progressed=true ONLY when the projection actually stamped this pass (real progress), so the
// leased recovery worker settles a genuinely-projected attempt and BACKS OFF one whose source is still absent or whose
// copy failed (poison isolation) rather than re-selecting it at the head every tick. A superseded/already-projected/
// tombstoned attempt returns progressed=false with no error (the fence rejected it). No local S3 client → nothing to
// project (not progress).
func ReprojectPublishedThumbnailAttempt(ctx context.Context, attemptID string) (bool, error) {
	dbh := backgroundDB()
	a, objs, found, err := LoadThumbnailAttempt(ctx, dbh, attemptID)
	if err != nil {
		return false, err
	}
	if !found || a.Status != "published" || s3Client == nil {
		return false, nil
	}
	logger := logging.NewLoggerWithService("foghorn-thumbnail-recovery")
	// Recovery records the same AUTHORITATIVE thumbnail_serving_cluster_id as the immediate path — the winning
	// assignment's persisted destination_cluster (the origin cluster the thumbnail was stored on). It never
	// touches origin/storage cluster (provenance / byte placement), which a dedicated serving-cluster field replaces.
	return projectAndMarkThumbnail(ctx, dbh, s3Client, attemptID, a.AssetKey, a.TenantID, a.DestinationCluster, objs, logger)
}

// ReassertThumbnailProjection is the eventual-convergence step: past the max-copy window, the CURRENT winner re-copies
// its version objects to the deterministic served key ONCE, correcting a straggler overwrite from an earlier loser
// whose accepted copy completed within that window, then clears the reassert clock. A straggler that lands AFTER the
// window (i.e. the provider tail exceeded projectionProviderAmbiguityWindow) is NOT corrected by this one-shot pass —
// the accepted, rare cosmetic residual risk documented there. If the asset was superseded or has gone
// terminal/tombstoned, no re-copy is done — the clock is simply cleared (one-shot). Returns progressed=true when
// the clock was cleared this pass (converged) so the recovery worker settles it; a failed re-copy leaves the clock set
// for a later retry (progressed=false → backoff). No local S3 client → nothing to do.
func ReassertThumbnailProjection(ctx context.Context, attemptID string) (bool, error) {
	dbh := backgroundDB()
	if dbh == nil || s3Client == nil {
		return false, nil
	}
	a, objs, found, err := LoadThumbnailAttempt(ctx, dbh, attemptID)
	if err != nil {
		return false, err
	}
	if !found {
		// Row gone (e.g. GC'd / deleted): the clock went with it. Nothing to re-copy; treat as converged.
		return true, nil
	}
	logger := logging.NewLoggerWithService("foghorn-thumbnail-reassert")
	// Re-copy ONLY while still the live, projected winner. gateThumbnailProjection(allowProjected=true) rejects a
	// superseded/tombstoned/terminal asset — then we skip the copy and just clear the clock (nothing to re-assert).
	live, gErr := gateThumbnailProjection(ctx, dbh, attemptID, a.AssetKey, true)
	if gErr != nil {
		return false, gErr
	}
	if live {
		if !copyThumbnailObjectsToDeterministic(ctx, s3Client, a.AssetKey, objs, logger) {
			return false, nil // transient copy failure → leave the clock set for a later pass
		}
	}
	if cErr := clearThumbnailReassert(ctx, dbh, attemptID); cErr != nil {
		return false, cErr
	}
	return true, nil
}

// CompleteThumbnailAttemptForRecovery re-drives a completion whose ThumbnailUploaded confirmation was lost (a
// dropped send, or a Foghorn crash after the node uploaded but before the attempt reached 'publishing'). The
// recovery reconciler invokes it for non-expired attempts stuck in a pre-publishing state past a staleness
// threshold: it re-runs the SAME idempotent verify -> promote -> publish core against the staged objects (HEAD
// on a not-yet-uploaded staging object simply leaves the attempt for the next pass). Without it, a one-shot VOD
// thumbnail whose completion was lost would be failed + swept at lease expiry and lost. Bound to the assigned
// node for best-effort backfill attribution only.
//
// Returns progressed=true ONLY when this pass drove the attempt to a TERMINAL state (published or settled-failed)
// — so the reconciler counts real completions, not attempts still stuck (a not-yet-uploaded / poison row leaves
// the attempt unchanged and returns false, and must not be reported as completed).
func CompleteThumbnailAttemptForRecovery(ctx context.Context, attemptID string, logger logging.Logger) (progressed bool, err error) {
	dbh := backgroundDB()
	a, objs, found, lErr := LoadThumbnailAttempt(ctx, dbh, attemptID)
	if lErr != nil {
		return false, lErr
	}
	if !found {
		return false, nil
	}
	switch a.Status {
	case "published", "failed":
		return false, nil // already terminal before this pass; not progress WE made
	}
	finishThumbnailPublication(ctx, false, a, objs, a.NodeID, logger)
	// finishThumbnailPublication reports failures only via logs; re-read to learn whether the attempt actually
	// reached a terminal state this pass (published or settled-failed) vs was left stuck for retry.
	after, _, ok, aErr := LoadThumbnailAttempt(ctx, dbh, attemptID)
	if aErr != nil {
		return false, aErr
	}
	if !ok {
		return true, nil // row gone (e.g. GC'd after publish) → it progressed
	}
	return after.Status == "published" || after.Status == "failed", nil
}

type chandlerInvalidateRequest struct {
	AssetKey string   `json:"assetKey"`
	Files    []string `json:"files"`
}

// canonicalThumbnailFiles is the fixed allowlist of thumbnail files an asset owns (mirrors Chandler's allowlist).
var canonicalThumbnailFiles = []string{"poster.jpg", "sprite.jpg", "sprite.vtt"}

// PushChandlerThumbnailInvalidate best-effort evicts a deleted asset's cached thumbnail objects from the in-cell
// Chandler so a warm cache does not keep serving bytes the cleanup sweep is removing. Chandler is a dumb cache with
// no delete/GONE semantics — the durable authority is the stream_cleanup_obligation tombstone (which fences
// re-publication) plus the prefix sweep that removes the objects; this only shrinks the cached-after-delete window
// below the cache TTL. Safe on any path that tombstones an asset (live-stream deletion, artifact soft-delete).
func PushChandlerThumbnailInvalidate(assetKey string, logger logging.Logger) {
	postChandlerInvalidate(chandlerInvalidateRequest{
		AssetKey: assetKey,
		Files:    canonicalThumbnailFiles,
	}, logger)
}

func invalidateChandlerThumbnailCache(thumbnailKey string, s3Keys []string, logger logging.Logger) {
	if thumbnailKey == "" || len(s3Keys) == 0 {
		return
	}
	files := make([]string, 0, len(s3Keys))
	seen := make(map[string]bool, len(s3Keys))
	for _, key := range s3Keys {
		file := filepath.Base(key)
		switch file {
		case "poster.jpg", "sprite.jpg", "sprite.vtt":
			if !seen[file] {
				seen[file] = true
				files = append(files, file)
			}
		}
	}
	if len(files) == 0 {
		return
	}
	postChandlerInvalidate(chandlerInvalidateRequest{
		AssetKey: thumbnailKey,
		Files:    files,
	}, logger)
}

// postChandlerInvalidate fans the invalidation request out to every configured in-cell Chandler, best-effort:
// missing token/URL or any transport/non-2xx failure is logged and skipped, never surfaced. Shared by the
// publish push (invalidateChandlerThumbnailCache) and the delete-eviction push (PushChandlerThumbnailInvalidate).
func postChandlerInvalidate(req chandlerInvalidateRequest, logger logging.Logger) {
	if req.AssetKey == "" || len(req.Files) == 0 {
		return
	}
	serviceToken := appconfig.Current().ServiceToken
	if serviceToken == "" {
		logger.Warn("SERVICE_TOKEN missing, skipping Chandler thumbnail cache invalidation")
		return
	}
	baseURLs := getChandlerInternalBaseURLs()
	if len(baseURLs) == 0 {
		logger.Warn("Chandler URL missing, skipping thumbnail cache invalidation")
		return
	}
	thumbnailKey := req.AssetKey
	files := req.Files
	body, err := json.Marshal(req)
	if err != nil {
		logger.WithError(err).Warn("Failed to encode Chandler cache invalidation request")
		return
	}

	for _, baseURL := range baseURLs {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/internal/assets/cache/invalidate", strings.NewReader(string(body)))
		if err != nil {
			cancel()
			logger.WithError(err).WithField("base_url", baseURL).Warn("Failed to build Chandler cache invalidation request")
			continue
		}
		httpReq.Header.Set("Authorization", "Bearer "+serviceToken)
		httpReq.Header.Set("Content-Type", "application/json")

		resp, err := http.DefaultClient.Do(httpReq)
		cancel()
		if err != nil {
			logger.WithError(err).WithFields(logging.Fields{
				"thumbnail_key": thumbnailKey,
				"base_url":      baseURL,
			}).Warn("Chandler thumbnail cache invalidation failed")
			continue
		}
		statusCode := resp.StatusCode
		_ = resp.Body.Close()
		if statusCode < 200 || statusCode >= 300 {
			logger.WithFields(logging.Fields{
				"thumbnail_key": thumbnailKey,
				"base_url":      baseURL,
				"status":        statusCode,
			}).Warn("Chandler thumbnail cache invalidation returned non-2xx")
			continue
		}
		logger.WithFields(logging.Fields{
			"thumbnail_key": thumbnailKey,
			"base_url":      baseURL,
			"files":         files,
		}).Debug("Chandler thumbnail cache invalidated")
	}
}

func getChandlerInternalBaseURLs() []string {
	if base := appconfig.Current().ChandlerInternalURL; base != "" {
		return splitChandlerBaseURLs(base)
	}
	return splitChandlerBaseURLs(getChandlerBaseURL())
}

func splitChandlerBaseURLs(raw string) []string {
	parts := strings.Split(raw, ",")
	baseURLs := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		baseURL := strings.TrimRight(strings.TrimSpace(part), "/")
		if baseURL == "" || seen[baseURL] {
			continue
		}
		seen[baseURL] = true
		baseURLs = append(baseURLs, baseURL)
	}
	return baseURLs
}

// markArtifactHasThumbnails flips has_thumbnails on the first confirmed
// artifact thumbnail upload and projects that state to Commodore once.
// nodeID is the uploading node; it backstops cluster attribution when the
// artifact row carries no cluster (e.g. clips of bare mist_native sources
// created before cluster stamping was made robust).
// markArtifactHasThumbnails returns whether the confirmation was AUTHORIZED (and therefore whether the caller
// may run the Chandler cache invalidation): true only for a tenant-entitled confirmation on an existing
// artifact row; false when there is no artifact row to bind (an unverifiable key — fail closed), when the
// reporting node is not entitled to the artifact's tenant, or on a DB error.
func markArtifactHasThumbnails(artifactHash, nodeID string, logger logging.Logger) bool {
	conn := backgroundDB()
	if conn == nil {
		logger.Warn("DB not available, cannot mark artifact thumbnails")
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Resolve the artifact's tenant + cluster context BEFORE any write so the reporting node can be
	// authorized. A key with no artifact row (e.g. a live stream_id thumbnail) has nothing to mark and no
	// tenant to bind — return quietly.
	row, selErr := foghorndb.New(conn).GetArtifactThumbnailMarkContext(ctx, artifactHash)
	if errors.Is(selErr, sql.ErrNoRows) {
		// No artifact row for this key: there is nothing to bind authorization against, so FAIL CLOSED —
		// an unverifiable key must not flip state or trigger a cache side effect. (Live stream thumbnails
		// carry no artifact row; their cache freshness relies on Chandler's TTL, and a per-stream serve
		// capability is the workload-identity RFC.)
		return false
	}
	tenantID, storageClusterID, originClusterID, alreadyMarked := row.TenantID, row.StorageClusterID, row.OriginClusterID, row.HasThumbnails
	if selErr != nil {
		logger.WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"error":         selErr,
		}).Error("Failed to resolve artifact for thumbnail marking")
		return false
	}
	// Bind the confirmation to the reporting node's tenant entitlement (same single-provider model as the PUT
	// minting path). A node not entitled to this tenant must not flip has_thumbnails or trigger the cache
	// side effects. FAIL CLOSED: a missing/empty artifact tenant is denied (an unbound tenant is not a pass),
	// as is any node the tenant check rejects.
	if tenantID == "" || !nodeMayServeTenant(nodeID, tenantID) {
		logger.WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"tenant_id":     tenantID,
			"node_id":       nodeID,
		}).Warn("Thumbnail confirmation denied: reporting node is not authorized for the artifact tenant")
		return false
	}

	if !alreadyMarked {
		if err := foghorndb.New(conn).MarkArtifactThumbnailPresent(ctx, artifactHash); err != nil {
			logger.WithFields(logging.Fields{
				"artifact_hash": artifactHash,
				"error":         err,
			}).Error("Failed to mark artifact has_thumbnails")
			return false
		}
		logger.WithField("artifact_hash", artifactHash).Info("Artifact thumbnails marked as uploaded")
	}

	cluster := storageClusterID.String
	if cluster == "" {
		cluster = originClusterID.String
	}
	if cluster == "" {
		// The artifact row never got a cluster stamped (stream-state
		// enrichment misses for bare mist_native sources). The uploading
		// node's cluster is ground truth here; backfill the row so freeze
		// resolution and playback URL construction heal too.
		if ns := state.DefaultManager().GetNodeState(nodeID); ns != nil && ns.ClusterID != "" {
			cluster = ns.ClusterID
		}
		if cluster == "" {
			cluster = localClusterID
		}
		if cluster != "" {
			if dbErr := foghorndb.New(conn).BackfillArtifactOriginCluster(ctx, foghorndb.BackfillArtifactOriginClusterParams{ArtifactHash: artifactHash, OriginClusterID: sql.NullString{String: cluster, Valid: true}}); dbErr != nil {
				logger.WithError(dbErr).WithField("artifact_hash", artifactHash).Warn("Failed to backfill artifact origin cluster")
			} else {
				logger.WithFields(logging.Fields{
					"artifact_hash": artifactHash,
					"cluster_id":    cluster,
				}).Info("Backfilled artifact origin cluster from uploading node")
			}
		}
	}
	// has_thumbnails and the origin/storage cluster are now on the authoritative
	// foghorn.artifacts row (written above); the artifact reconciler projects them onto the
	// Commodore catalog with its revision guard, so no unguarded direct projection is done here.
	return true
}

// getChandlerBaseURL returns the configured, cached, or derived Chandler base URL.
func getChandlerBaseURL() string {
	settings := appconfig.Current()
	chandlerBase := settings.ChandlerBaseURL
	if chandlerBase != "" {
		return chandlerBase
	}
	if cached := cachedChandlerBaseURL(); cached != "" {
		return cached
	}
	if derived := resolvePlatformChandlerBaseURL(); derived != "" {
		cacheChandlerBaseURL(derived)
		return derived
	}
	if chandlerBase == "" {
		chandlerHost := settings.ChandlerHost
		chandlerPort := settings.ChandlerPort
		if chandlerHost == "" {
			chandlerHost = "chandler"
		}
		if chandlerPort == "" {
			chandlerPort = "18020"
		}
		chandlerBase = "http://" + chandlerHost + ":" + chandlerPort
	}
	return chandlerBase
}

// explicitLocalChandlerConfigured reports whether this deployment names ONE explicit local Chandler origin via
// CHANDLER_BASE_URL — the single-cluster / local-nginx model where every asset URL is served from this cell. It is the
// only positive signal that the local Chandler is the correct serving origin for a stream whose ingest cluster is
// unknown; a managed multi-cell deployment leaves it empty (per-cluster origins are derived from Quartermaster), where
// an unresolved cluster must NOT silently resolve to this cell.
func explicitLocalChandlerConfigured() bool {
	return appconfig.Current().ChandlerBaseURL != ""
}

// chandlerPerClusterCache caches per-cluster Chandler asset origins resolved
// via Quartermaster. 5-minute TTL per cluster. The cache is keyed by
// cluster_id; empty cluster_id and resolution failures are NOT cached so
// transient Quartermaster outages don't poison subsequent lookups.
var (
	chandlerPerClusterMu    sync.RWMutex
	chandlerPerClusterCache = map[string]chandlerCachedURL{}
)

type chandlerCachedURL struct {
	url        string
	resolvedAt time.Time
}

const chandlerPerClusterTTL = 5 * time.Minute

// getChandlerBaseURLForCluster returns the public Chandler asset origin for
// the named cluster. Local/single-node deployments set CHANDLER_BASE_URL so
// asset URLs stay on the nginx /assets route; managed deployments can derive a
// per-cluster Chandler origin from Quartermaster metadata. Per-cluster cache
// state is independent of `resolvedChandlerBaseURL`, so a per-cluster lookup
// never mutates the platform-level Chandler URL that other callers depend on.
//
// Returns "" if the cluster ID is empty, no cluster lookup is configured, the
// Quartermaster lookup fails, or the cluster has no slug/base-domain.
func getChandlerBaseURLForCluster(clusterID string) string {
	if explicit := appconfig.Current().ChandlerBaseURL; explicit != "" {
		return strings.TrimRight(explicit, "/")
	}

	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return ""
	}

	chandlerPerClusterMu.RLock()
	if entry, ok := chandlerPerClusterCache[clusterID]; ok && time.Since(entry.resolvedAt) < chandlerPerClusterTTL {
		chandlerPerClusterMu.RUnlock()
		return entry.url
	}
	chandlerPerClusterMu.RUnlock()

	if getClusterFn == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cluster, err := getClusterFn(ctx, clusterID)
	if err != nil || cluster == nil {
		return ""
	}
	baseDomain := pkgdns.NormalizeDomainScope(cluster.GetBaseUrl())
	if baseDomain == "" {
		return ""
	}
	clusterSlug := pkgdns.ClusterSlug(clusterID, cluster.GetClusterName())
	if clusterSlug == "" {
		return ""
	}
	fqdn, ok := pkgdns.ServiceFQDN("chandler", clusterSlug+"."+baseDomain)
	if !ok || fqdn == "" {
		return ""
	}
	url := "https://" + fqdn

	chandlerPerClusterMu.Lock()
	chandlerPerClusterCache[clusterID] = chandlerCachedURL{url: url, resolvedAt: time.Now()}
	chandlerPerClusterMu.Unlock()

	return url
}

// clearChandlerPerClusterCache resets the per-cluster Chandler URL cache. Test
// hook only — production callers should not invalidate this cache directly.
func clearChandlerPerClusterCache() {
	chandlerPerClusterMu.Lock()
	chandlerPerClusterCache = map[string]chandlerCachedURL{}
	chandlerPerClusterMu.Unlock()
}

func SendClaimedStopSessionsContext(ctx context.Context, nodeID string, req *ipcpb.StopSessionsRequest) error {
	err := SendLocalClaimedStopSessionsContext(ctx, nodeID, req)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	return relayFailure(err, commandRelay.forward(ctx, &foghornrelaypb.ForwardCommandRequest{TargetNodeId: nodeID, Command: &foghornrelaypb.ForwardCommandRequest_StopClaimedSessions{StopClaimedSessions: req}}))
}
