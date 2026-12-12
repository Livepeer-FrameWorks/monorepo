package federation

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	prometheusp "github.com/prometheus/client_model/go"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var peerIdentityMismatches = promauto.NewCounter(prometheus.CounterOpts{
	Name: "foghorn_peer_identity_mismatches_total",
	Help: "Federation requests whose authenticated node is not a Foghorn serving the claimed cluster",
})

var peerUnaryRefusals = promauto.NewCounter(prometheus.CounterOpts{
	Name: "foghorn_peer_unary_refusals_total",
	Help: "Federation unary calls rejected for missing or inconsistent peer identity",
})

func PeerIdentityDiagnostics() (mismatches, unaryRefusals float64) {
	for i, counter := range []prometheus.Counter{peerIdentityMismatches, peerUnaryRefusals} {
		var sample prometheusp.Metric
		if err := counter.Write(&sample); err == nil {
			value := sample.GetCounter().GetValue()
			if i == 0 {
				mismatches = value
			} else {
				unaryRefusals = value
			}
		}
	}
	return mismatches, unaryRefusals
}

// unauthenticatedPeerChannelsAcceptedThrough is the last release that accepts
// a PeerChannel or a cluster-claiming unary federation call whose caller
// presents no service identity. Foghorns before v0.3.18 dial without a client
// certificate, and cells upgrade one at a time, so this release still has to
// federate with them. The release after it refuses every unauthenticated
// claim; TestUnauthenticatedPeerChannelWindow
// fails once the release catalog moves past this version, so the acceptance
// below cannot outlive its window unnoticed.
const unauthenticatedPeerChannelsAcceptedThrough = "v0.3.18"

const (
	// peerIdentityRatchetTTL bounds how long a cluster that authenticated
	// keeps its unauthenticated channels refused after its last authenticated
	// channel ended. Live channels refresh it every peerIdentityRatchetRefresh,
	// idle ones included, so a connected cell never lapses.
	peerIdentityRatchetTTL     = time.Hour
	peerIdentityRatchetRefresh = 10 * time.Minute

	// A node's served clusters change only on reassignment, so one lookup
	// covers every channel the node opens within peerNodeClustersFresh. During
	// a Quartermaster outage the last answer stands for peerNodeClustersStale,
	// as Quartermaster's peer set does; a node never seen before is refused.
	peerNodeClustersFresh = time.Minute
	peerNodeClustersStale = 24 * time.Hour
)

// PeerNodeClusters answers which clusters the Foghorn on a node serves, per
// Quartermaster's service assignments. It is how an authenticated node is
// bound to the cluster id its PeerChannel claims.
type PeerNodeClusters interface {
	ClustersServedByNode(ctx context.Context, nodeID string) ([]string, error)
}

// PeerIdentityConfig is what the federation server needs to authenticate a
// PeerChannel: the internal CA that issued every Foghorn's leaf, and the
// Quartermaster mapping from a node to the clusters its Foghorn serves.
type PeerIdentityConfig struct {
	CAFile string
	Nodes  PeerNodeClusters
}

type peerChannelIdentity int

const (
	// peerChannelUnauthenticated: the caller presented no service identity.
	peerChannelUnauthenticated peerChannelIdentity = iota
	// peerChannelAuthenticated: the caller's internal-CA leaf names a Foghorn
	// node that Quartermaster assigns to the claimed cluster.
	peerChannelAuthenticated
)

func (i peerChannelIdentity) String() string {
	if i == peerChannelAuthenticated {
		return "authenticated"
	}
	return "unauthenticated"
}

// authenticatePeerChannel binds the cluster id a PeerChannel claims to the
// caller's transport identity; see authenticatePeerCaller.
func (s *FederationServer) authenticatePeerChannel(ctx context.Context, claimed string) (peerChannelIdentity, error) {
	return s.authenticatePeerCaller(ctx, "PeerChannel", claimed)
}

// authenticatePeerCaller binds the cluster a federation caller claims to its
// transport identity. PeerChannel and every unary federation method go through
// it. A presented identity that fails verification is refused; when the call
// claims a cluster, the identity must also name a Foghorn whose node serves
// that cluster. A caller with no identity is a Foghorn from before
// identities, or one whose leaf predates them; it is admitted only inside the
// upgrade window and only for a cluster that has not authenticated recently.
// An empty claim is a call that names no caller cluster, so only a presented
// identity is checked.
func (s *FederationServer) authenticatePeerCaller(ctx context.Context, rpc, claimed string) (peerChannelIdentity, error) {
	chain := grpcutil.PeerCertificates(ctx)
	if len(chain) > 0 && s.peerIdentity.CAFile != "" {
		identity, err := s.verifyPeerCertificate(chain)
		switch {
		case err == nil:
			if claimed == "" {
				return peerChannelAuthenticated, nil
			}
			if bindErr := s.bindPeerNode(ctx, rpc, identity, claimed); bindErr != nil {
				return peerChannelUnauthenticated, bindErr
			}
			return peerChannelAuthenticated, nil
		case !errors.Is(err, grpcutil.ErrNoServiceIdentity):
			s.logger.WithError(err).WithFields(logging.Fields{"rpc": rpc, "claimed_cluster": claimed}).Warn("Refusing federation caller whose service identity does not verify")
			return peerChannelUnauthenticated, status.Error(codes.PermissionDenied, "peer service identity does not verify")
		}
	}
	if claimed == "" {
		return peerChannelUnauthenticated, nil
	}
	return peerChannelUnauthenticated, s.admitUnauthenticatedPeer(ctx, rpc, claimed)
}

func (s *FederationServer) verifyPeerCertificate(chain []*x509.Certificate) (grpcutil.ServiceIdentity, error) {
	roots, err := s.peerAuth.internalCAPool(s.peerIdentity.CAFile)
	if err != nil {
		return grpcutil.ServiceIdentity{}, fmt.Errorf("load internal CA: %w", err)
	}
	return grpcutil.VerifyServiceIdentity(chain, roots, time.Now())
}

func (s *FederationServer) bindPeerNode(ctx context.Context, rpc string, identity grpcutil.ServiceIdentity, claimed string) error {
	log := s.logger.WithFields(logging.Fields{"rpc": rpc, "claimed_cluster": claimed, "peer_node": identity.NodeID, "peer_service": identity.ServiceType})
	if identity.ServiceType != "foghorn" {
		peerIdentityMismatches.Inc()
		log.Warn("Refusing federation caller that is not Foghorn")
		return status.Error(codes.PermissionDenied, "federation caller is not a Foghorn")
	}
	if s.peerIdentity.Nodes == nil {
		log.Error("Refusing federation caller: no node-to-cluster authority is wired")
		return status.Error(codes.Unavailable, "peer identity authority unavailable")
	}
	clusters, err := s.peerIdentity.Nodes.ClustersServedByNode(ctx, identity.NodeID)
	if err != nil {
		log.WithError(err).Warn("Cannot bind federation caller to its node; the peer will retry")
		return status.Error(codes.Unavailable, "peer identity authority unavailable")
	}
	if !slices.Contains(clusters, claimed) {
		peerIdentityMismatches.Inc()
		log.WithField("served_clusters", clusters).Warn("Refusing federation caller claiming a cluster its authenticated node does not serve")
		return status.Error(codes.PermissionDenied, "cluster_id is not served by the authenticated peer")
	}
	if s.cache != nil && s.peerAuth.markDue(claimed, time.Now()) {
		if err := s.cache.MarkPeerIdentityAuthenticated(ctx, claimed); err != nil {
			s.peerAuth.forgetMark(claimed)
			log.WithError(err).Warn("Failed to record that the peer cluster authenticates")
		}
	}
	return nil
}

func (s *FederationServer) admitUnauthenticatedPeer(ctx context.Context, rpc, claimed string) error {
	log := s.logger.WithFields(logging.Fields{"rpc": rpc, "claimed_cluster": claimed})
	if !unauthenticatedPeerChannelsAccepted() {
		log.Warn("Refusing federation caller without a service identity")
		return status.Error(codes.Unauthenticated, "federation caller requires a service identity")
	}
	if s.cache == nil {
		return nil
	}
	authenticated, err := s.cache.PeerIdentityAuthenticated(ctx, claimed)
	if err != nil {
		log.WithError(err).Warn("Cannot tell whether the peer cluster authenticates; refusing its unauthenticated call")
		return status.Error(codes.Unavailable, "peer identity state unavailable")
	}
	if authenticated {
		log.Warn("Refusing unauthenticated federation caller for a cluster whose Foghorns authenticate")
		return status.Error(codes.Unauthenticated, "peer cluster authenticates; unauthenticated caller refused")
	}
	return nil
}

// peerAuthState is what caller authentication keeps per process so that a
// unary call costs neither a CA file read nor a Redis write each time. The
// zero value is ready to use.
type peerAuthState struct {
	mu        sync.Mutex
	caFile    string
	caModTime time.Time
	caSize    int64
	caPool    *x509.CertPool
	marked    map[string]time.Time
}

// internalCAPool returns the internal CA bundle, re-read whenever the file
// changes: Privateer rewrites it when the CA rotates.
func (a *peerAuthState) internalCAPool(caFile string) (*x509.CertPool, error) {
	info, err := os.Stat(caFile)
	if err != nil {
		return nil, fmt.Errorf("stat internal CA %q: %w", caFile, err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.caPool != nil && a.caFile == caFile && a.caModTime.Equal(info.ModTime()) && a.caSize == info.Size() {
		return a.caPool, nil
	}
	pool, err := grpcutil.LoadInternalCAPool(caFile)
	if err != nil {
		return nil, err
	}
	a.caFile, a.caModTime, a.caSize, a.caPool = caFile, info.ModTime(), info.Size(), pool
	return pool, nil
}

// markDue reports whether this process should write the cluster's
// authenticated mark now; it writes it at most once per refresh interval,
// which keeps the mark well inside its TTL.
func (a *peerAuthState) markDue(clusterID string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if last, ok := a.marked[clusterID]; ok && now.Sub(last) < peerIdentityRatchetRefresh {
		return false
	}
	if a.marked == nil {
		a.marked = make(map[string]time.Time)
	}
	a.marked[clusterID] = now
	return true
}

func (a *peerAuthState) forgetMark(clusterID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.marked, clusterID)
}

// keepPeerIdentityRatchet refreshes the authenticated mark for the life of an
// authenticated channel, which may carry no frames for hours.
func (s *FederationServer) keepPeerIdentityRatchet(ctx context.Context, clusterID string) {
	if s.cache == nil {
		return
	}
	ticker := time.NewTicker(peerIdentityRatchetRefresh)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.cache.MarkPeerIdentityAuthenticated(ctx, clusterID); err != nil && ctx.Err() == nil {
				s.logger.WithError(err).WithField("peer_cluster", clusterID).Warn("Failed to refresh that the peer cluster authenticates")
			}
		}
	}
}

func unauthenticatedPeerChannelsAccepted() bool {
	return unauthenticatedPeerChannelsAcceptedThrough != ""
}

// peerNodeQuartermaster is the Quartermaster surface the node binding reads.
type peerNodeQuartermaster interface {
	ListServiceInstances(ctx context.Context, clusterID, serviceID, nodeID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListServiceInstancesResponse, error)
	ListServiceClusterAssignments(ctx context.Context, instanceID, serviceType string) (*quartermasterpb.ListServiceClusterAssignmentsResponse, error)
}

// QuartermasterPeerNodes resolves a node to the clusters its Foghorn serves:
// the node's Foghorn instances, then each instance's active assignments. A
// Foghorn instance registers under its host's infrastructure cluster and is
// assigned to the media clusters it serves, so the assignments, not the
// registration, carry the cluster id a PeerChannel names.
type QuartermasterPeerNodes struct {
	qm  peerNodeQuartermaster
	now func() time.Time

	mu    sync.Mutex
	nodes map[string]peerNodeEntry
}

type peerNodeEntry struct {
	clusters  []string
	fetchedAt time.Time
}

// NewQuartermasterPeerNodes builds the node binding over a Quartermaster client.
func NewQuartermasterPeerNodes(qm peerNodeQuartermaster) *QuartermasterPeerNodes {
	return &QuartermasterPeerNodes{qm: qm, now: time.Now, nodes: make(map[string]peerNodeEntry)}
}

// ClustersServedByNode returns the clusters the node's running Foghorns are
// assigned to.
func (q *QuartermasterPeerNodes) ClustersServedByNode(ctx context.Context, nodeID string) ([]string, error) {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return nil, errors.New("node id required")
	}
	q.mu.Lock()
	cached, known := q.nodes[nodeID]
	q.mu.Unlock()
	now := q.now()
	if known && now.Sub(cached.fetchedAt) < peerNodeClustersFresh {
		return cached.clusters, nil
	}
	clusters, err := q.fetch(ctx, nodeID)
	if err != nil {
		if known && now.Sub(cached.fetchedAt) < peerNodeClustersStale {
			return cached.clusters, nil
		}
		return nil, err
	}
	q.mu.Lock()
	q.nodes[nodeID] = peerNodeEntry{clusters: clusters, fetchedAt: now}
	q.mu.Unlock()
	return clusters, nil
}

func (q *QuartermasterPeerNodes) fetch(ctx context.Context, nodeID string) ([]string, error) {
	if q.qm == nil {
		return nil, errors.New("quartermaster unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var clusters []string
	pagination := &commonpb.CursorPaginationRequest{First: 200}
	for {
		resp, err := q.qm.ListServiceInstances(ctx, "", "foghorn", nodeID, pagination)
		if err != nil {
			return nil, fmt.Errorf("list Foghorn instances on node %s: %w", nodeID, err)
		}
		for _, instance := range resp.GetInstances() {
			if instance.GetServiceId() != "foghorn" || instance.GetNodeId() != nodeID || instance.GetInstanceId() == "" ||
				strings.EqualFold(instance.GetStatus(), "stopped") {
				continue
			}
			assigned, err := q.qm.ListServiceClusterAssignments(ctx, instance.GetInstanceId(), "foghorn")
			if err != nil {
				return nil, fmt.Errorf("list assignments of Foghorn instance %s: %w", instance.GetInstanceId(), err)
			}
			for _, clusterID := range assigned.GetClusterIds() {
				if clusterID != "" && !slices.Contains(clusters, clusterID) {
					clusters = append(clusters, clusterID)
				}
			}
		}
		page := resp.GetPagination()
		if page == nil || !page.GetHasNextPage() || page.GetEndCursor() == "" {
			break
		}
		after := page.GetEndCursor()
		pagination = &commonpb.CursorPaginationRequest{First: 200, After: &after}
	}
	return clusters, nil
}
