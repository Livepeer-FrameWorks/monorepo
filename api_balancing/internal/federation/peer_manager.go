package federation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"frameworks/api_balancing/internal/artifactoutbox"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/geo"
	"frameworks/api_balancing/internal/playbackformat"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	foghornfed "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn/federation"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// PeerManager manages PeerChannel lifecycles and periodic peer discovery.
// It reconciles the peer list from Quartermaster every five minutes and maintains
// one PeerChannel per peer cluster for bidirectional telemetry exchange.
// In multi-replica deployments, only the leader instance runs the active
// peering loop (Redis-based leader lease).
type PeerManager struct {
	clusterID              string
	controlCellID          string
	instanceID             string // unique per-process, for leader election
	pool                   federationPeerPool
	peerDiscovery          clusterPeerDiscovery
	cache                  *RemoteEdgeCache
	logger                 logging.Logger
	decklogClient          *decklog.BatchedClient
	ownerTenantID          string
	selfGeoFunc            func() (float64, float64, string)
	artifactTenantResolver func(ctx context.Context, hashes []string) (map[string]string, error)
	erasedTenants          func(ctx context.Context, tenantIDs []string) ([]string, error)
	knownErasedTenants     map[string]struct{} // leader-owned: what erasedTenants last answered
	canPurgeMemberships    func(context.Context, []control.AdmissionEffectFence) (map[string]bool, error)

	mu                            sync.RWMutex
	peers                         map[string]*peerState      // cluster_id -> peer state
	streamPeers                   map[string]map[string]bool // cluster_id -> set of active stream names
	streamTenants                 map[string]string          // stream name -> tenant id
	streamMemberships             map[string]StreamPeerMembership
	trackedTenantRefs             map[string]map[string]int
	trackedAddrRefs               map[string]map[string]map[int64]int
	trackedAlwaysOnRefs           map[string]int
	trackedCellRefs               map[string]map[string]int // cluster -> control cell -> active memberships naming it
	quartermasterHints            map[string]PeerHint       // leader-owned: Quartermaster's last answer, replaced only by its next one
	quartermasterHintsRefreshedAt time.Time                 // when Quartermaster last answered; reported while it is unreachable
	nextPeerRunnerToken           uint64
	done                          chan struct{}
	isLeader                      bool
	leaderReady                   bool
	reconnectBackoff              time.Duration
	tombstoneScanCursor           uint64
	// sharedConnected is the leader's published PeerChannel snapshot
	// (cluster -> address) as last loaded by a non-leader replica.
	sharedConnected         map[string]string
	sharedConnectedLoadedAt time.Time

	unresolvedAdMu     sync.Mutex
	unresolvedAdLogged map[string]time.Time // artifact_hash -> last skip log, throttles the 30s ad loop
}

type peerLifecycleType int

const (
	peerAlwaysOn     peerLifecycleType = iota // official ↔ preferred cluster pair
	peerStreamScoped                          // other subscribed clusters
)

type peerState struct {
	addr string
	// addrs is every known replica, addr first. The peer channel starts on
	// addr and moves along addrs when a replica refuses or drops it.
	addrs         []string
	controlCellID string
	tenantIDs     []string
	tenantSet     map[string]struct{}
	lifecycle     peerLifecycleType
	cancel        context.CancelFunc
	stream        foghornfederationpb.FoghornFederation_PeerChannelClient
	mailbox       *peerMailbox // frames for the per-peer writer goroutine; producers enqueue, never Send directly
	lastRefresh   time.Time
	connected     bool
	runnerToken   uint64
}

type peerConnectRequest struct {
	clusterID string
	state     *peerState
	token     uint64
}

type clusterPeerDiscovery interface {
	ListPeers(ctx context.Context, clusterID string) (*quartermasterpb.ListPeersResponse, error)
}

type federationPeerClient interface {
	OpenPeerChannel(ctx context.Context) (foghornfederationpb.FoghornFederation_PeerChannelClient, error)
}

type federationPeerPool interface {
	GetOrCreate(clusterID, addr string) (federationPeerClient, error)
	Touch(clusterID string)
	Warm(cellID string, addrs []string)
}

type foghornPoolAdapter struct {
	pool *foghorn.FoghornPool
}

type foghornPeerClient struct {
	client *foghorn.GRPCClient
}

func newFoghornPoolAdapter(pool *foghorn.FoghornPool) federationPeerPool {
	if pool == nil {
		return nil
	}
	return &foghornPoolAdapter{pool: pool}
}

func (a *foghornPoolAdapter) GetOrCreate(clusterID, addr string) (federationPeerClient, error) {
	client, err := a.pool.GetOrCreate(clusterID, addr)
	if err != nil {
		return nil, err
	}
	return &foghornPeerClient{client: client}, nil
}

func (a *foghornPoolAdapter) Touch(clusterID string) {
	a.pool.Touch(clusterID)
}

func (a *foghornPoolAdapter) Warm(cellID string, addrs []string) {
	a.pool.Warm(cellID, addrs)
}

// OpenPeerChannel opens the channel once the replica's connection is ready.
// Opening waits for readiness without bound, which on a stopped replica would
// hold the channel until that replica returned instead of trying another.
func (c *foghornPeerClient) OpenPeerChannel(ctx context.Context) (foghornfederationpb.FoghornFederation_PeerChannelClient, error) {
	if conn := c.client.Conn(); conn != nil {
		if err := awaitConnReady(ctx, conn, peerChannelConnectTimeout); err != nil {
			return nil, err
		}
	}
	return foghornfed.For(c.client).Federation().PeerChannel(ctx)
}

// PeerManagerConfig holds dependencies for the peer manager.
type PeerManagerConfig struct {
	ClusterID     string
	ControlCellID string
	InstanceID    string // unique per-process; used for leader lease
	Pool          *foghorn.FoghornPool
	QM            *quartermaster.GRPCClient
	PeerDiscovery clusterPeerDiscovery
	Cache         *RemoteEdgeCache
	Logger        logging.Logger
	DecklogClient *decklog.BatchedClient
	OwnerTenantID string
	SelfGeoFunc   func() (float64, float64, string) // lat, lon, location — avoids import cycle with handlers
	// ArtifactTenantResolver batch-resolves artifact hashes to tenant ids from
	// the artifact registry. Artifacts outlive their streams, so in-memory
	// stream state alone cannot attribute warm files from ended streams.
	ArtifactTenantResolver func(ctx context.Context, hashes []string) (map[string]string, error)
	// ErasedTenants returns which of the tenants this cell erases or has erased.
	// They are left out of the peer set, which is kept in Redis.
	ErasedTenants func(ctx context.Context, tenantIDs []string) ([]string, error)
	// CanPurgeMemberships proves through the admission ledger that no pending callback at or below
	// an ended membership revision can still issue TrackStream.
	CanPurgeMemberships func(context.Context, []control.AdmissionEffectFence) (map[string]bool, error)
}

// NewPeerManager creates and starts a new peer manager.
func NewPeerManager(cfg PeerManagerConfig) *PeerManager {
	peerDiscovery := cfg.PeerDiscovery
	if peerDiscovery == nil {
		peerDiscovery = cfg.QM
	}

	pm := &PeerManager{
		clusterID:              cfg.ClusterID,
		controlCellID:          cfg.ControlCellID,
		instanceID:             cfg.InstanceID,
		pool:                   newFoghornPoolAdapter(cfg.Pool),
		peerDiscovery:          peerDiscovery,
		cache:                  cfg.Cache,
		logger:                 cfg.Logger,
		decklogClient:          cfg.DecklogClient,
		ownerTenantID:          cfg.OwnerTenantID,
		selfGeoFunc:            cfg.SelfGeoFunc,
		artifactTenantResolver: cfg.ArtifactTenantResolver,
		erasedTenants:          cfg.ErasedTenants,
		canPurgeMemberships:    cfg.CanPurgeMemberships,
		peers:                  make(map[string]*peerState),
		streamPeers:            make(map[string]map[string]bool),
		streamTenants:          make(map[string]string),
		streamMemberships:      make(map[string]StreamPeerMembership),
		trackedTenantRefs:      make(map[string]map[string]int),
		trackedAddrRefs:        make(map[string]map[string]map[int64]int),
		trackedAlwaysOnRefs:    make(map[string]int),
		trackedCellRefs:        make(map[string]map[string]int),
		quartermasterHints:     make(map[string]PeerHint),
		done:                   make(chan struct{}),
		reconnectBackoff:       peerReconnectBackoff,
		unresolvedAdLogged:     make(map[string]time.Time),
	}
	go pm.run()
	go pm.keepPeerCellsWarm(pm.pool)
	return pm
}

// peerCellWarmInterval is how often every replica re-reads the peer set and
// pre-dials the Foghorns of each peer control cell.
const peerCellWarmInterval = 15 * time.Second

// keepPeerCellsWarm keeps a connection to every known replica of every peer
// control cell, keyed by cell as placement and origin-pull calls address
// them. It runs on every replica, leader or not, because each serves those
// calls with budgets too short to include a TCP and TLS handshake.
func (pm *PeerManager) keepPeerCellsWarm(pool federationPeerPool) {
	if pool == nil {
		return
	}
	ticker := time.NewTicker(peerCellWarmInterval)
	defer ticker.Stop()
	for {
		pm.warmPeerCells(pool)
		select {
		case <-pm.done:
			return
		case <-ticker.C:
		}
	}
}

func (pm *PeerManager) warmPeerCells(pool federationPeerPool) {
	pm.mu.RLock()
	cells := make([]string, 0, len(pm.peers))
	for _, peer := range pm.peers {
		if peer.controlCellID != "" && peer.controlCellID != pm.controlCellID && !slices.Contains(cells, peer.controlCellID) {
			cells = append(cells, peer.controlCellID)
		}
	}
	pm.mu.RUnlock()
	for _, cellID := range cells {
		if addrs := pm.GetControlCellAddrs(cellID); len(addrs) > 0 {
			pool.Warm(cellID, addrs)
		}
	}
}

func (pm *PeerManager) SetOwnerTenantID(ownerTenantID string) {
	if ownerTenantID == "" {
		return
	}
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.ownerTenantID = ownerTenantID
}

// emitFederationEvent sends a topology/lifecycle event to Decklog (fire-and-forget).
// Automatically enriches with local/remote geo from self-geo and peer cache.
func (pm *PeerManager) emitFederationEvent(data *ipcpb.FederationEventData) {
	pm.enrichFederationEventGeo(data)

	if data.GetTenantId() == "" {
		pm.logger.WithFields(logging.Fields{
			"event_type":    data.GetEventType().String(),
			"local_cluster": data.GetLocalCluster(),
		}).Warn("Skipping federation event without tenant_id")
		return
	}
	if pm.decklogClient == nil {
		return
	}
	go func() {
		if err := artifactoutbox.EnqueueFederationEvent(data); err != nil {
			pm.logger.WithError(err).Debug("Failed to emit federation event")
		}
	}()
}

func (pm *PeerManager) enrichFederationEventGeo(data *ipcpb.FederationEventData) {
	if data.TenantId == nil {
		pm.mu.RLock()
		tenantID := pm.ownerTenantID
		pm.mu.RUnlock()
		if tenantID != "" {
			data.TenantId = &tenantID
		}
	}
	if data.LocalCluster == "" {
		data.LocalCluster = pm.clusterID
	}
	if data.ControlCellId == nil && pm.controlCellID != "" {
		controlCellID := pm.controlCellID
		data.ControlCellId = &controlCellID
	}
	if data.RemoteCluster == "" && data.PeerCluster != nil {
		data.RemoteCluster = data.GetPeerCluster()
	}
	if data.LocalLat == nil && pm.selfGeoFunc != nil {
		lat, lon, _ := pm.selfGeoFunc()
		if geo.IsValidLatLon(lat, lon) {
			data.LocalLat = &lat
			data.LocalLon = &lon
		}
	}
	// Remote geo is deliberately left unset. It used to come from a peer's
	// heartbeat frame, which no cell sends any more, and the coordinate pair
	// (0, 0) is a valid point off West Africa rather than a sentinel — stamping
	// it would record every peer at Null Island and be indistinguishable from a
	// real position. An unset column honestly reads as unknown.
}

// Close stops the peer manager and all PeerChannel streams.
func (pm *PeerManager) Close() {
	close(pm.done)
	pm.disconnectAllPeers()
	if pm.cache != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		pm.cache.ReleaseLeaderLease(ctx, leaderRole, pm.instanceID)
	}
}

// disconnectAllPeers cancels all peer connections and clears the peer map.
func (pm *PeerManager) disconnectAllPeers() {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	for id, ps := range pm.peers {
		if ps.cancel != nil {
			ps.cancel()
		}
		delete(pm.peers, id)
	}
}

// GetPeers returns a snapshot of known peer cluster IDs and addresses.
func (pm *PeerManager) GetPeers() map[string]string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	result := make(map[string]string, len(pm.peers))
	for id, ps := range pm.peers {
		result[id] = ps.addr
	}
	return result
}

// NoticePeers lists the peer cells to tell of a change to an artifact, with
// the address each is reached at ("" when not known yet), and reports whether
// the cell's peer set is known at all. The live peer map is empty while a
// replica starts and while leadership changes hands, so it is joined with
// Quartermaster's peer set: the leader's last answer, or else the copy the
// leader stored in Redis, which outlives a handover. known is false only when
// neither has ever answered, so an empty list then is not taken for a cell
// without peers.
func (pm *PeerManager) NoticePeers() (peers map[string]string, known bool) {
	pm.mu.RLock()
	peers = make(map[string]string, len(pm.peers)+len(pm.quartermasterHints))
	for id, ps := range pm.peers {
		peers[id] = ps.addr
	}
	known = !pm.quartermasterHintsRefreshedAt.IsZero()
	for id, hint := range pm.quartermasterHints {
		if _, ok := peers[id]; !ok {
			peers[id] = hint.Addr
		}
	}
	pm.mu.RUnlock()
	if !known && pm.cache != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		hints, _, found, err := pm.cache.LoadQuartermasterPeerSnapshot(ctx)
		if err != nil {
			pm.logger.WithError(err).Warn("Cannot read Quartermaster's last peer set for a replaced-version notice")
			return peers, false
		}
		known = found
		for id, hint := range hints {
			if _, ok := peers[id]; !ok {
				peers[id] = hint.Addr
			}
		}
	}
	delete(peers, pm.clusterID)
	delete(peers, "")
	return peers, known
}

// GetPeerAddr returns the gRPC address for a peer cluster, or empty if unknown.
func (pm *PeerManager) GetPeerAddr(clusterID string) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if ps, ok := pm.peers[clusterID]; ok {
		return ps.addr
	}
	return ""
}

// GetControlCellAddr resolves only explicitly advertised control-cell identities.
// Several virtual clusters may share a cell and advertise different HA replicas;
// choose deterministically without requiring an established telemetry channel.
func (pm *PeerManager) GetControlCellAddr(cellID string) string {
	if !validPullIdentity(cellID) {
		return ""
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	address := ""
	for _, peer := range pm.peers {
		if peer.controlCellID == cellID && peer.addr != "" && (address == "" || peer.addr < address) {
			address = peer.addr
		}
	}
	return address
}

// GetControlCellAddrs lists every known replica of a control cell: the address
// GetControlCellAddr returns first, then the other replicas the cell's clusters
// advertise, in lexical order. Callers fail over along the list.
func (pm *PeerManager) GetControlCellAddrs(cellID string) []string {
	primary := pm.GetControlCellAddr(cellID)
	if primary == "" {
		return nil
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	var others []string
	for _, peer := range pm.peers {
		if peer.controlCellID != cellID {
			continue
		}
		for _, addr := range peerReplicaAddrs(peer.addr, peer.addrs) {
			if addr != primary && !slices.Contains(others, addr) {
				others = append(others, addr)
			}
		}
	}
	slices.Sort(others)
	return append([]string{primary}, others...)
}

// PeerControlCell reports the control cell a peer cluster is known to belong to,
// and whether that is known at all. Knowledge comes from stream memberships and
// from the peer set, whose records are supplied by Quartermaster and Commodore,
// never by the peer itself — so unlike a cell id read off the wire it can be
// used to refuse an impersonated one. Conflicting cells across active
// memberships read as unknown, matching how conflicting addresses are treated.
func (pm *PeerManager) PeerControlCell(clusterID string) (string, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	cells := pm.trackedCellRefs[clusterID]
	if len(cells) > 1 {
		return "", false
	}
	for cellID := range cells {
		return cellID, true
	}
	if ps := pm.peers[clusterID]; ps != nil && ps.controlCellID != "" {
		return ps.controlCellID, true
	}
	return "", false
}

// PeerKnown reports whether the cluster is in this cell's peer set, from
// Quartermaster's census or a stream membership.
func (pm *PeerManager) PeerKnown(clusterID string) bool {
	if pm == nil || clusterID == "" {
		return false
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if _, ok := pm.peers[clusterID]; ok {
		return true
	}
	return len(pm.trackedCellRefs[clusterID]) > 0
}

// IsPeerConnected returns whether the cell's PeerChannel to a given cluster is
// active. Only the leader holds PeerChannels; every other replica answers from
// the leader's published snapshot, so request-path routing gives the same
// answer on whichever replica a viewer lands on.
func (pm *PeerManager) IsPeerConnected(clusterID string) bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	ps, ok := pm.peers[clusterID]
	if !ok {
		return false
	}
	if pm.isLeader || pm.cache == nil {
		return ps.connected
	}
	if pm.sharedConnectedLoadedAt.IsZero() || time.Since(pm.sharedConnectedLoadedAt) >= peerConnectivityTTL {
		return false
	}
	addr, connected := pm.sharedConnected[clusterID]
	// A leader connected to a different endpoint than this replica would dial
	// is not evidence that this replica's address works.
	return connected && addr != "" && addr == ps.addr
}

// connectedPeerAddrsLocked is the leader's current PeerChannel view.
func (pm *PeerManager) connectedPeerAddrsLocked() map[string]string {
	connected := make(map[string]string, len(pm.peers))
	for clusterID, ps := range pm.peers {
		if ps.connected && ps.addr != "" {
			connected[clusterID] = ps.addr
		}
	}
	return connected
}

// publishPeerConnectivity shares the leader's PeerChannel view with the other
// replicas of this cell.
func (pm *PeerManager) publishPeerConnectivity() {
	if pm.cache == nil {
		return
	}
	pm.mu.RLock()
	if !pm.isLeader {
		pm.mu.RUnlock()
		return
	}
	snapshot := PeerConnectivity{
		LeaderInstanceID: pm.instanceID,
		PublishedAtMilli: time.Now().UnixMilli(),
		Connected:        pm.connectedPeerAddrsLocked(),
	}
	pm.mu.RUnlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := pm.cache.PublishPeerConnectivity(ctx, snapshot); err != nil {
		pm.logger.WithError(err).Warn("Failed to publish federation peer connectivity")
	}
}

// loadPeerConnectivity refreshes a non-leader's copy of the leader's
// PeerChannel view.
func (pm *PeerManager) loadPeerConnectivity() error {
	if pm.cache == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	snapshot, ok, err := pm.cache.GetPeerConnectivity(ctx)
	if err != nil {
		return err
	}
	connected := map[string]string{}
	if ok && snapshot.Connected != nil {
		connected = snapshot.Connected
	}
	pm.mu.Lock()
	previous := pm.sharedConnected
	pm.sharedConnected = connected
	pm.sharedConnectedLoadedAt = time.Now()
	pm.mu.Unlock()
	for clusterID, addr := range connected {
		if previous[clusterID] != addr {
			pm.logger.WithFields(logging.Fields{"peer_cluster": clusterID, "peer_addr": addr, "leader_instance_id": snapshot.LeaderInstanceID}).Info("Federation peer reachable via cell leader")
		}
	}
	for clusterID := range previous {
		if _, still := connected[clusterID]; !still {
			pm.logger.WithFields(logging.Fields{"peer_cluster": clusterID, "leader_snapshot": ok}).Info("Federation peer no longer reachable via cell leader")
		}
	}
	return nil
}

// LeaderInstanceID returns the instance currently holding PeerManager leadership ("" when unknown):
// self when leading, otherwise the leader-lease holder from Redis. Used to route leader-affine
// durable obligations (federation broadcasts) to the replica that can actually execute them.
func (pm *PeerManager) LeaderInstanceID() string {
	pm.mu.Lock()
	leading := pm.isLeader
	pm.mu.Unlock()
	if leading {
		return pm.instanceID
	}
	if pm.cache == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return pm.cache.GetLeaderInstance(ctx, leaderRole)
}

// IsLeader reports whether this replica currently holds PeerManager leadership. Only the leader
// opens PeerChannel connections, so federation lifecycle broadcasts are meaningful only from the
// leader — a non-leader broadcast would reach zero peers while looking successful.
func (pm *PeerManager) IsLeader() bool {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.isLeader && pm.leaderReady
}

func (pm *PeerManager) quartermasterContributorID() string {
	return pm.instanceID + ":quartermaster"
}

func (pm *PeerManager) shouldSendStreamToPeer(peerID string, ps *peerState, streamName, tenantID string) bool {
	if len(ps.tenantIDs) > 0 && tenantID != "" && !peerHasTenant(ps, tenantID) {
		return false
	}
	if tenantID != "" && len(ps.tenantIDs) == 0 && ps.lifecycle == peerStreamScoped {
		return false
	}
	if ps.lifecycle == peerStreamScoped {
		streams := pm.streamPeers[peerID]
		if len(streams) == 0 || !streams[streamName] {
			return false
		}
	}
	return true
}

// PeerExcludesTenant reports that this peer is known not to carry the tenant.
// It answers only from positive knowledge: an unknown peer, or one whose tenant
// scope has not been populated, returns false. We run the Foghorns, so a gap in
// our own view of a peer is far likelier than a peer overstepping, and turning
// that gap into a refusal would drop legitimate events. Mirrors the send-side
// rule in shouldSendStreamToPeer, which also only refuses on a populated set.
func (pm *PeerManager) PeerExcludesTenant(clusterID, tenantID string) bool {
	if pm == nil || clusterID == "" || tenantID == "" {
		return false
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	ps, ok := pm.peers[clusterID]
	if !ok || ps == nil || (len(ps.tenantIDs) == 0 && len(ps.tenantSet) == 0) {
		return false
	}
	return !peerHasTenant(ps, tenantID)
}

func peerHasTenant(ps *peerState, tenantID string) bool {
	if ps == nil {
		return false
	}
	if ps.tenantSet != nil {
		_, ok := ps.tenantSet[tenantID]
		return ok
	}
	return slices.Contains(ps.tenantIDs, tenantID)
}

func replacePeerTenants(ps *peerState, tenantIDs []string) {
	ps.tenantIDs = append(ps.tenantIDs[:0], tenantIDs...)
	ps.tenantSet = make(map[string]struct{}, len(ps.tenantIDs))
	for _, tenantID := range ps.tenantIDs {
		ps.tenantSet[tenantID] = struct{}{}
	}
}

// TrackStream durably records one generation's complete peer set. The return value is false when a
// newer revision or an ended equal revision already owns the membership; callers must not emit the
// stale generation's lifecycle event in that case.
func (pm *PeerManager) TrackStream(ctx context.Context, streamName, tenantID, sourceGeneration string, sourceRevision int64, admissionHints []control.AdmissionPeerHint) (bool, error) {
	streamName = strings.TrimSpace(streamName)
	tenantID = strings.TrimSpace(tenantID)
	sourceGeneration = strings.TrimSpace(sourceGeneration)
	if streamName == "" || tenantID == "" || sourceGeneration == "" || sourceRevision <= 0 {
		return false, errors.New("federation stream tracking requires stream, tenant, generation, and positive revision")
	}
	peerHints := make(map[string]PeerHint, len(admissionHints))
	membership := StreamPeerMembership{
		StreamName: streamName, TenantID: tenantID, SourceGeneration: sourceGeneration,
		SourceRevision: sourceRevision, Active: true,
	}
	for _, admissionHint := range admissionHints {
		clusterID := strings.TrimSpace(admissionHint.ClusterID)
		addr := strings.TrimSpace(admissionHint.Addr)
		if clusterID == "" || addr == "" {
			return false, errors.New("federation stream tracking received an incomplete durable peer hint")
		}
		if clusterID == pm.clusterID || control.IsServedCluster(clusterID) {
			continue
		}
		if existing, ok := peerHints[clusterID]; ok {
			if existing.Addr != addr || existing.AlwaysOn != admissionHint.AlwaysOn {
				return false, fmt.Errorf("federation stream tracking has conflicting hints for peer %s", clusterID)
			}
			continue
		}
		controlCellID := strings.TrimSpace(admissionHint.ControlCellID)
		peerHints[clusterID] = PeerHint{Addr: addr, ControlCellID: controlCellID, AlwaysOn: admissionHint.AlwaysOn, Tenants: []string{tenantID}}
		membership.Peers = append(membership.Peers, StreamPeerTarget{ClusterID: clusterID, Addr: addr, AlwaysOn: admissionHint.AlwaysOn, ControlCellID: controlCellID})
	}
	var err error
	membership, err = normalizeStreamPeerMembership(membership)
	if err != nil {
		return false, err
	}
	if pm.cache != nil {
		current, persistErr := pm.cache.SetStreamPeerMembership(ctx, membership)
		if persistErr != nil {
			return false, fmt.Errorf("persist federation stream membership: %w", persistErr)
		}
		if !current {
			return false, nil
		}
	}
	pm.mu.Lock()
	var replacedPeers []StreamPeerTarget
	if previous, ok := pm.streamMemberships[streamName]; ok {
		switch {
		case previous.SourceRevision > membership.SourceRevision:
			pm.mu.Unlock()
			return false, nil
		case previous.SourceRevision == membership.SourceRevision && previous.SourceGeneration != membership.SourceGeneration:
			pm.mu.Unlock()
			return false, errors.New("federation stream tracking revision conflicts with another generation")
		case previous.SourceRevision == membership.SourceRevision && !previous.Active:
			pm.mu.Unlock()
			return false, nil
		case previous.SourceRevision == membership.SourceRevision && !streamPeerMembershipEqual(previous, membership):
			pm.mu.Unlock()
			return false, errors.New("federation stream tracking revision conflicts with another peer set")
		case previous.SourceRevision == membership.SourceRevision:
			toConnect := pm.importAdmissionPeerHintsLocked(peerHints)
			pm.mu.Unlock()
			pm.connectAuthorityPeers(toConnect)
			return true, pm.streamMembershipReadiness(ctx, membership)
		}
		pm.removeStreamMembershipLocked(previous)
		replacedPeers = previous.Peers
	}
	pm.addStreamMembershipLocked(membership)
	pm.closeUntrackedStreamScopedPeersLocked(replacedPeers, streamName)
	toConnect := pm.importAdmissionPeerHintsLocked(peerHints)
	pm.mu.Unlock()
	pm.connectAuthorityPeers(toConnect)
	return true, pm.streamMembershipReadiness(ctx, membership)
}

func (pm *PeerManager) streamMembershipReadiness(ctx context.Context, membership StreamPeerMembership) error {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	var readinessErr error
	for _, peer := range membership.Peers {
		if err := ctx.Err(); err != nil {
			return errors.Join(readinessErr, err)
		}
		ps := pm.peers[peer.ClusterID]
		if ps == nil {
			readinessErr = errors.Join(readinessErr, fmt.Errorf("federation peer %s has no imported discovery hint", peer.ClusterID))
		} else if !ps.connected || ps.stream == nil {
			readinessErr = errors.Join(readinessErr, fmt.Errorf("federation peer %s is not connected", peer.ClusterID))
		}
	}
	return readinessErr
}

// UntrackStream installs a revision tombstone and removes only the matching generation. If a
// stream-scoped peer has no remaining active streams, its PeerChannel is closed.
func (pm *PeerManager) UntrackStream(ctx context.Context, streamName, tenantID, sourceGeneration string, sourceRevision int64) error {
	streamName = strings.TrimSpace(streamName)
	tenantID = strings.TrimSpace(tenantID)
	sourceGeneration = strings.TrimSpace(sourceGeneration)
	if streamName == "" || tenantID == "" || sourceGeneration == "" || sourceRevision <= 0 {
		return errors.New("federation stream untracking requires stream, tenant, generation, and positive revision")
	}
	tombstone := StreamPeerMembership{
		StreamName: streamName, TenantID: tenantID, SourceGeneration: sourceGeneration,
		SourceRevision: sourceRevision, Active: false, EndedAtUnixMilli: time.Now().UnixMilli(),
	}
	var err error
	tombstone, err = normalizeStreamPeerMembership(tombstone)
	if err != nil {
		return err
	}
	if pm.cache != nil {
		current, err := pm.cache.EndStreamPeerMembership(ctx, tombstone)
		if err != nil {
			return fmt.Errorf("end federation stream membership: %w", err)
		}
		if !current {
			return nil
		}
	}
	pm.mu.Lock()
	previous, tracked := pm.streamMemberships[streamName]
	if tracked && previous.SourceRevision > sourceRevision {
		pm.mu.Unlock()
		return nil
	}
	if tracked && previous.SourceRevision == sourceRevision && previous.SourceGeneration != sourceGeneration {
		pm.mu.Unlock()
		return errors.New("federation stream untracking revision conflicts with another generation")
	}
	if tracked {
		pm.removeStreamMembershipLocked(previous)
	}
	if pm.cache == nil {
		// Without shared Redis, the in-process tombstone is the only stale callback fence.
		pm.addStreamMembershipLocked(tombstone)
	}
	pm.closeUntrackedStreamScopedPeersLocked(previous.Peers, streamName)
	pm.mu.Unlock()
	return ctx.Err()
}

func streamPeerMembershipEqual(a, b StreamPeerMembership) bool {
	return a.Version == b.Version && a.StreamName == b.StreamName && a.TenantID == b.TenantID &&
		a.SourceGeneration == b.SourceGeneration && a.SourceRevision == b.SourceRevision &&
		a.Active == b.Active && slices.Equal(a.Peers, b.Peers)
}

func (pm *PeerManager) closeUntrackedStreamScopedPeersLocked(peers []StreamPeerTarget, streamName string) {
	for _, peer := range peers {
		ps, ok := pm.peers[peer.ClusterID]
		if !ok || ps.lifecycle != peerStreamScoped || len(pm.streamPeers[peer.ClusterID]) != 0 {
			continue
		}
		if ps.cancel != nil {
			ps.cancel()
		}
		delete(pm.peers, peer.ClusterID)
		pm.logger.WithFields(map[string]interface{}{
			"peer_cluster": peer.ClusterID,
			"stream":       streamName,
		}).Info("Closed stream-scoped peer (no remaining streams)")
	}
}

func (pm *PeerManager) addStreamMembershipLocked(membership StreamPeerMembership) {
	pm.streamMemberships[membership.StreamName] = membership
	if !membership.Active {
		return
	}
	pm.streamTenants[membership.StreamName] = membership.TenantID
	for _, peer := range membership.Peers {
		if pm.streamPeers[peer.ClusterID] == nil {
			pm.streamPeers[peer.ClusterID] = make(map[string]bool)
		}
		pm.streamPeers[peer.ClusterID][membership.StreamName] = true
		if pm.trackedTenantRefs[peer.ClusterID] == nil {
			pm.trackedTenantRefs[peer.ClusterID] = make(map[string]int)
		}
		pm.trackedTenantRefs[peer.ClusterID][membership.TenantID]++
		if pm.trackedAddrRefs[peer.ClusterID] == nil {
			pm.trackedAddrRefs[peer.ClusterID] = make(map[string]map[int64]int)
		}
		if pm.trackedAddrRefs[peer.ClusterID][peer.Addr] == nil {
			pm.trackedAddrRefs[peer.ClusterID][peer.Addr] = make(map[int64]int)
		}
		pm.trackedAddrRefs[peer.ClusterID][peer.Addr][membership.SourceRevision]++
		if peer.AlwaysOn {
			pm.trackedAlwaysOnRefs[peer.ClusterID]++
		}
		if peer.ControlCellID != "" {
			if pm.trackedCellRefs[peer.ClusterID] == nil {
				pm.trackedCellRefs[peer.ClusterID] = make(map[string]int)
			}
			pm.trackedCellRefs[peer.ClusterID][peer.ControlCellID]++
		}
	}
}

func (pm *PeerManager) removeStreamMembershipLocked(membership StreamPeerMembership) {
	delete(pm.streamMemberships, membership.StreamName)
	if !membership.Active {
		return
	}
	delete(pm.streamTenants, membership.StreamName)
	for _, peer := range membership.Peers {
		if streams := pm.streamPeers[peer.ClusterID]; streams != nil {
			delete(streams, membership.StreamName)
			if len(streams) == 0 {
				delete(pm.streamPeers, peer.ClusterID)
			}
		}
		decrementRef(pm.trackedTenantRefs[peer.ClusterID], membership.TenantID)
		if len(pm.trackedTenantRefs[peer.ClusterID]) == 0 {
			delete(pm.trackedTenantRefs, peer.ClusterID)
		}
		decrementRevisionRef(pm.trackedAddrRefs[peer.ClusterID][peer.Addr], membership.SourceRevision)
		if len(pm.trackedAddrRefs[peer.ClusterID][peer.Addr]) == 0 {
			delete(pm.trackedAddrRefs[peer.ClusterID], peer.Addr)
		}
		if len(pm.trackedAddrRefs[peer.ClusterID]) == 0 {
			delete(pm.trackedAddrRefs, peer.ClusterID)
		}
		if peer.AlwaysOn {
			pm.trackedAlwaysOnRefs[peer.ClusterID]--
			if pm.trackedAlwaysOnRefs[peer.ClusterID] <= 0 {
				delete(pm.trackedAlwaysOnRefs, peer.ClusterID)
			}
		}
		if peer.ControlCellID != "" {
			decrementRef(pm.trackedCellRefs[peer.ClusterID], peer.ControlCellID)
			if len(pm.trackedCellRefs[peer.ClusterID]) == 0 {
				delete(pm.trackedCellRefs, peer.ClusterID)
			}
		}
	}
}

func decrementRevisionRef(refs map[int64]int, revision int64) {
	if refs == nil {
		return
	}
	refs[revision]--
	if refs[revision] <= 0 {
		delete(refs, revision)
	}
}

func decrementRef(refs map[string]int, key string) {
	if refs == nil {
		return
	}
	refs[key]--
	if refs[key] <= 0 {
		delete(refs, key)
	}
}

// loadStreamPeerMembershipsFromRedis installs only the exact active membership snapshot. Ended
// records remain in Redis until ledger-coordinated cleanup, but never inflate leader process state.
func (pm *PeerManager) loadStreamPeerMembershipsFromRedis() error {
	if pm.cache == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	all, err := pm.cache.LoadAllStreamPeerMemberships(ctx)
	if err != nil {
		return fmt.Errorf("load stream peers on leader takeover: %w", err)
	}
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.streamPeers = make(map[string]map[string]bool)
	pm.streamTenants = make(map[string]string)
	pm.streamMemberships = make(map[string]StreamPeerMembership)
	pm.trackedTenantRefs = make(map[string]map[string]int)
	pm.trackedAddrRefs = make(map[string]map[string]map[int64]int)
	pm.trackedAlwaysOnRefs = make(map[string]int)
	pm.trackedCellRefs = make(map[string]map[string]int)
	for _, membership := range all {
		if !membership.Active {
			continue
		}
		filtered := membership.Peers[:0]
		for _, peer := range membership.Peers {
			if peer.ClusterID != pm.clusterID && !control.IsServedCluster(peer.ClusterID) {
				filtered = append(filtered, peer)
			}
		}
		membership.Peers = filtered
		pm.addStreamMembershipLocked(membership)
	}
	if len(pm.streamMemberships) > 0 {
		pm.logger.WithField("active_stream_count", len(pm.streamMemberships)).Info("Restored active stream-peer memberships from Redis")
	}
	return nil
}

func (pm *PeerManager) cleanupStreamMembershipTombstones(ctx context.Context) error {
	if pm.cache == nil || pm.canPurgeMemberships == nil {
		return nil
	}
	records, next, err := pm.cache.ScanEndedStreamPeerMemberships(ctx, pm.tombstoneScanCursor, streamPeerTombstoneScanCount)
	if err != nil {
		return err
	}
	pm.tombstoneScanCursor = next
	cutoff := time.Now().Add(-streamPeerTombstoneRetention).UnixMilli()
	candidates := make([]StreamPeerMembership, 0, len(records))
	fences := make([]control.AdmissionEffectFence, 0, len(records))
	for _, record := range records {
		if record.EndedAtUnixMilli > cutoff {
			continue
		}
		candidates = append(candidates, record)
		fences = append(fences, control.AdmissionEffectFence{
			TenantID: record.TenantID, InternalName: record.StreamName, SourceRevision: record.SourceRevision,
		})
	}
	if len(fences) == 0 {
		return nil
	}
	purgeable, err := pm.canPurgeMemberships(ctx, fences)
	if err != nil {
		return fmt.Errorf("prove ended membership cleanup safety: %w", err)
	}
	approved := make([]StreamPeerMembership, 0, len(candidates))
	for _, record := range candidates {
		if !purgeable[record.StreamName] {
			continue
		}
		approved = append(approved, record)
	}
	if len(approved) == 0 {
		return nil
	}
	if _, err := pm.cache.PurgeEndedStreamPeerMemberships(ctx, approved); err != nil {
		return err
	}
	return nil
}

const (
	peerRefreshInterval = 5 * time.Minute // reconciliation only; demand-driven path handles fast discovery
	// peerRefreshTimeout bounds one Quartermaster peer read. The leader renews
	// its lease from the loop that runs the read, once per streamAdPushInterval,
	// so the read plus that interval must stay inside leaderLeaseTTL or an
	// unreachable Quartermaster hands leadership between replicas.
	peerRefreshTimeout = 5 * time.Second
	// streamAdPushInterval paces stream advertisements. Peers hold a peer's live
	// streams for remoteLiveStreamTTL (30s), so six of these intervals fit inside
	// the window a single missed push has to make up.
	streamAdPushInterval = 5 * time.Second
	artifactPushInterval = 30 * time.Second
	peerReconnectBackoff = 10 * time.Second
	// peerReplicaFailoverDelay separates tries of the peer cell's replicas
	// within one pass.
	peerReplicaFailoverDelay = 250 * time.Millisecond
	// peerChannelConnectTimeout bounds how long one replica may take to
	// accept the connection before the next replica is tried.
	peerChannelConnectTimeout    = 5 * time.Second
	streamPeerTombstoneRetention = time.Hour
	streamPeerTombstoneScanCount = int64(512)
	maintenanceInterval          = 10 * time.Second
	// leaderAcquireInterval is how often a standby replica tries to take a
	// lease its crashed holder can no longer renew. Only the leader advertises
	// this cell's streams, and peers drop a stream's advertised source 30s
	// after the edge report it carries, which is up to one edge report
	// interval (10s) old when sent. The lease TTL (15s) plus this poll must
	// leave the new leader room to connect and advertise inside what remains.
	leaderAcquireInterval = time.Second
	// standbySyncInterval paces a standby replica's reload of peer addresses
	// and leader connectivity from Redis, independent of the lease poll.
	standbySyncInterval = 5 * time.Second
	leaderRole          = "peer_manager"
)

// run is the main goroutine. It loops trying to acquire the leader lease;
// once acquired it runs the active peering loop until the lease is lost.
// Non-leaders periodically sync peer addresses from Redis so that
// GetPeerAddr works on every replica.
func (pm *PeerManager) run() {
	var loadedAt time.Time
	for {
		select {
		case <-pm.done:
			return
		default:
		}

		if pm.tryAcquireLease() {
			pm.runAsLeader()
			loadedAt = time.Time{}
		}

		if time.Since(loadedAt) >= standbySyncInterval {
			loadedAt = time.Now()
			if err := pm.loadPeerAddressesFromRedis(); err != nil {
				pm.logger.WithError(err).Debug("Failed to load federation peer authority")
			}
			if err := pm.loadPeerConnectivity(); err != nil {
				pm.logger.WithError(err).Warn("Failed to load federation peer connectivity from the cell leader")
			}
		}

		select {
		case <-pm.done:
			return
		case <-time.After(leaderAcquireInterval):
		}
	}
}

func (pm *PeerManager) tryAcquireLease() bool {
	if pm.cache == nil {
		return true // no Redis → single-instance mode, always leader
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return pm.cache.TryAcquireLeaderLease(ctx, leaderRole, pm.instanceID)
}

func (pm *PeerManager) renewLease() bool {
	if pm.cache == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return pm.cache.RenewLeaderLease(ctx, leaderRole, pm.instanceID)
}

// runAsLeader runs the full peering lifecycle: refresh peers, push telemetry,
// push summaries, and check replication completion. Returns when leadership
// is lost or pm.done is closed.
func (pm *PeerManager) runAsLeader() {
	pm.logger.WithField("instance_id", pm.instanceID).Info("Acquired PeerManager leadership")

	defer func() {
		pm.mu.Lock()
		wasReady := pm.leaderReady
		pm.isLeader = false
		pm.leaderReady = false
		pm.mu.Unlock()
		if wasReady {
			pm.emitFederationEvent(&ipcpb.FederationEventData{
				EventType: ipcpb.FederationEventType_LEADER_LOST,
				Role:      strPtr("peer_manager"),
			})
		}
		pm.disconnectAllPeers()
		if pm.cache != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := pm.cache.PublishPeerHints(ctx, pm.quartermasterContributorID(), map[string]PeerHint{}); err != nil {
				pm.logger.WithError(err).Debug("Failed to revoke Quartermaster peer contribution on leader exit")
			}
			pm.cache.ReleaseLeaderLease(ctx, leaderRole, pm.instanceID)
		}
		pm.logger.Info("Released PeerManager leadership")
	}()

	if err := pm.loadStreamPeerMembershipsFromRedis(); err != nil {
		pm.logger.WithError(err).Warn("Cannot reconstruct exact stream-peer state; relinquishing leadership")
		return
	}
	// The term starts from Quartermaster's last stored answer, so a handover
	// while Quartermaster is unreachable keeps the cell's peers; the refresh
	// below replaces it as soon as Quartermaster answers.
	quartermasterHints, confirmedAt, err := pm.loadQuartermasterPeerSnapshot()
	if err != nil {
		pm.logger.WithError(err).Warn("Cannot read Quartermaster's last peer set; relinquishing leadership")
		return
	}
	pm.mu.Lock()
	pm.quartermasterHints = quartermasterHints
	pm.quartermasterHintsRefreshedAt = confirmedAt
	pm.isLeader = true
	pm.leaderReady = false
	pm.mu.Unlock()
	if len(quartermasterHints) > 0 {
		pm.publishQuartermasterHints()
	}
	if err := pm.loadPeerAddressesFromRedis(); err != nil {
		pm.logger.WithError(err).Warn("Cannot establish exact federation authority; relinquishing leadership")
		return
	}
	pm.mu.Lock()
	pm.leaderReady = true
	pm.mu.Unlock()
	pm.emitFederationEvent(&ipcpb.FederationEventData{
		EventType: ipcpb.FederationEventType_LEADER_ACQUIRED,
		Role:      strPtr("peer_manager"),
	})
	pm.refreshPeers()
	// The first renewal below is one advertisement interval away; renewing
	// here keeps the startup reads and refresh out of the lease budget.
	if !pm.renewLease() {
		pm.logger.Warn("Lost PeerManager leader lease while starting, stepping down")
		return
	}

	// Subscribe for the duration of this leadership term: changes arrive when
	// they happen, and the ticker below stays as the backstop.
	watchCtx, stopWatch := context.WithCancel(context.Background())
	watchDone := make(chan struct{})
	// Leadership exit revokes this instance's peer-hint contribution, and that
	// revoke has to be its last write. Cancelling alone would let a publish
	// already past its leadership check land afterwards and restore the
	// departed leader's hints until their TTL expired, so exit waits for the
	// subscription goroutine to finish.
	defer func() {
		stopWatch()
		<-watchDone
	}()
	go func() {
		defer close(watchDone)
		pm.watchPeers(watchCtx)
	}()

	// The stream-advertisement tick keeps the telemetry interval: advertisements
	// are what peers actually consume, and this cadence is what their freshness
	// gates are tuned against.
	refreshTicker := time.NewTicker(peerRefreshInterval)
	advertisementTicker := time.NewTicker(streamAdPushInterval)
	artifactTicker := time.NewTicker(artifactPushInterval)
	maintenanceTicker := time.NewTicker(maintenanceInterval)
	defer refreshTicker.Stop()
	defer advertisementTicker.Stop()
	defer artifactTicker.Stop()
	defer maintenanceTicker.Stop()

	for {
		select {
		case <-pm.done:
			return
		case <-refreshTicker.C:
			// Replace the leader's authoritative Quartermaster contribution; refreshPeers then
			// reconciles it with independently leased demand discoveries.
			pm.refreshPeers()
		case <-advertisementTicker.C:
			if !pm.renewLease() {
				pm.logger.Warn("Lost PeerManager leader lease, stepping down")
				return
			}
			pm.publishPeerConnectivity()
			pm.pushStreamAds()
			pm.checkReplicationCompletion()
			pm.recordProgress()
		case <-artifactTicker.C:
			pm.pushArtifacts()
		case <-maintenanceTicker.C:
			// Quartermaster remains leased. Active membership changes only through incremental
			// track/untrack records; proven-safe ended fences are collected separately below.
			pm.publishQuartermasterHints()
			if err := pm.loadPeerAddressesFromRedis(); err != nil {
				pm.logger.WithError(err).Warn("Failed to reconcile federation peer authority")
			}
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := pm.cleanupStreamMembershipTombstones(cleanupCtx); err != nil {
				pm.logger.WithError(err).Warn("Failed to clean ended stream-peer membership fences")
			}
			cleanupCancel()
		}
	}
}

func (pm *PeerManager) loadQuartermasterPeerSnapshot() (map[string]PeerHint, time.Time, error) {
	if pm.cache == nil {
		return make(map[string]PeerHint), time.Time{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	hints, confirmedAt, found, err := pm.cache.LoadQuartermasterPeerSnapshot(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	if !found {
		return make(map[string]PeerHint), time.Time{}, nil
	}
	return hints, confirmedAt, nil
}

// refreshPeers queries Quartermaster for peer clusters and manages connections.
func (pm *PeerManager) refreshPeers() {
	if pm.peerDiscovery == nil {
		pm.logger.Warn("Skipping federation peer refresh: peer discovery source is nil")
		return
	}

	// One attempt that does not wait for a ready connection: an unreachable
	// Quartermaster answers at once and the periodic refresh and the watch try
	// again later.
	ctx, cancel := context.WithTimeout(clients.WithSingleAttempt(context.Background()), peerRefreshTimeout)
	defer cancel()

	resp, err := pm.peerDiscovery.ListPeers(ctx, pm.clusterID)
	if err != nil {
		// The last answer stays in force: Quartermaster is the only writer of
		// the peer set, so its outage freezes the set rather than emptying it.
		pm.mu.RLock()
		confirmedAt := pm.quartermasterHintsRefreshedAt
		peers := len(pm.quartermasterHints)
		pm.mu.RUnlock()
		fields := logging.Fields{"quartermaster_peers": peers}
		if !confirmedAt.IsZero() {
			fields["unconfirmed_for"] = time.Since(confirmedAt).Round(time.Second).String()
		}
		pm.logger.WithError(err).WithFields(fields).Warn("Failed to refresh federation peers; keeping Quartermaster's last peer set")
		return
	}
	pm.applyQuartermasterPeers(resp)
}

// applyQuartermasterPeers replaces this leader's authoritative contribution.
// Reconciliation with independently leased demand discoveries happens in
// loadPeerAddressesFromRedis, so a periodic refresh and a streamed change land
// through exactly the same path.
func (pm *PeerManager) applyQuartermasterPeers(resp *quartermasterpb.ListPeersResponse) {
	hints := make(map[string]PeerHint, len(resp.GetPeers()))
	confirmedAt := time.Now()
	erased := pm.erasedTenantsOf(resp.GetPeers())
	// The previous answer is read and replaced under one lock so a concurrent
	// refresh and watch delivery cannot carry an address from a superseded set.
	pm.mu.Lock()
	for _, peer := range resp.GetPeers() {
		if strings.TrimSpace(peer.ClusterId) == "" || peer.ClusterId == pm.clusterID {
			continue
		}
		tenants := make([]string, 0, len(peer.SharedTenantIds))
		for _, tenantID := range peer.SharedTenantIds {
			if _, found := erased[tenantID]; !found {
				tenants = append(tenants, tenantID)
			}
		}
		// A hint without tenants is open to all of them.
		if len(tenants) == 0 && len(peer.SharedTenantIds) > 0 {
			continue
		}
		addr := strings.TrimSpace(peer.FoghornAddr)
		addrs := peerReplicaAddrs(addr, peer.FoghornAddrs)
		if addr == "" {
			// Quartermaster lists only healthy Foghorns, so a cluster that still
			// shares tenants but has no address has every Foghorn restarting or
			// unhealthy. Its last known addresses stay so the leader keeps
			// redialing them; the peer leaves the set only when Quartermaster
			// stops naming the cluster.
			previous, known := pm.quartermasterHints[peer.ClusterId]
			if !known || previous.Addr == "" || len(tenants) == 0 {
				continue
			}
			addr = previous.Addr
			addrs = append([]string(nil), previous.Addrs...)
		}
		hints[peer.ClusterId] = PeerHint{
			Addr:          addr,
			Addrs:         addrs,
			ControlCellID: peer.ControlCellId,
			AlwaysOn:      true,
			Tenants:       tenants,
		}
	}
	pm.quartermasterHints = hints
	pm.quartermasterHintsRefreshedAt = confirmedAt
	pm.mu.Unlock()
	if pm.cache != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := pm.cache.StoreQuartermasterPeerSnapshot(ctx, hints, confirmedAt); err != nil {
			pm.logger.WithError(err).Warn("Failed to store Quartermaster's peer set for leader handover")
		}
		cancel()
	}
	pm.publishQuartermasterHints()
	if err := pm.loadPeerAddressesFromRedis(); err != nil {
		pm.logger.WithError(err).Warn("Failed to reconcile refreshed federation peers")
	}
}

// erasedTenantsOf returns the shared tenants that this cell erases or has
// erased. Quartermaster names them until it erases its own records. While the
// erasures cannot be read, the last answer counts.
func (pm *PeerManager) erasedTenantsOf(peers []*quartermasterpb.PeerCluster) map[string]struct{} {
	pm.mu.RLock()
	known := pm.knownErasedTenants
	pm.mu.RUnlock()
	var tenantIDs []string
	for _, peer := range peers {
		tenantIDs = append(tenantIDs, peer.GetSharedTenantIds()...)
	}
	slices.Sort(tenantIDs)
	tenantIDs = slices.Compact(tenantIDs)
	if pm.erasedTenants == nil || len(tenantIDs) == 0 {
		return known
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	answer, err := pm.erasedTenants(ctx, tenantIDs)
	if err != nil {
		pm.logger.WithError(err).Warn("Failed to read which accounts are erased; leaving out those known so far")
		return known
	}
	erased := make(map[string]struct{}, len(answer))
	for _, tenantID := range answer {
		erased[tenantID] = struct{}{}
	}
	pm.mu.Lock()
	pm.knownErasedTenants = erased
	pm.mu.Unlock()
	return erased
}

func (pm *PeerManager) localPeerHints() map[string]PeerHint {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.localPeerHintsLocked()
}

func (pm *PeerManager) localPeerHintsLocked() map[string]PeerHint {
	hints := pm.trackedPeerHintsLocked()
	mergePeerHintMaps(hints, pm.quartermasterHints)
	return hints
}

func (pm *PeerManager) trackedPeerHintsLocked() map[string]PeerHint {
	hints := make(map[string]PeerHint, len(pm.trackedAddrRefs))
	for clusterID, addresses := range pm.trackedAddrRefs {
		tenants := pm.trackedTenantRefs[clusterID]
		if len(addresses) == 0 || len(tenants) == 0 {
			continue
		}
		addr, ok := unambiguousTrackedAddress(addresses)
		if !ok {
			// Publisher source revisions do not order topology observations. Omitting a conflicting
			// peer fails closed unless leased Quartermaster authority supplies it during the merge.
			continue
		}
		tenantList := make([]string, 0, len(tenants))
		for tenantID := range tenants {
			tenantList = append(tenantList, tenantID)
		}
		slices.Sort(tenantList)
		// A control cell is carried only when every active membership agrees on it;
		// conflicting cells fail closed the same way conflicting addresses do.
		controlCellID := ""
		if cells := pm.trackedCellRefs[clusterID]; len(cells) == 1 {
			for cellID := range cells {
				controlCellID = cellID
			}
		}
		hints[clusterID] = PeerHint{
			Addr:          addr,
			ControlCellID: controlCellID,
			AlwaysOn:      pm.trackedAlwaysOnRefs[clusterID] > 0,
			Tenants:       tenantList,
		}
	}
	return hints
}

func unambiguousTrackedAddress(addresses map[string]map[int64]int) (string, bool) {
	var selected string
	for addr, revisions := range addresses {
		for _, count := range revisions {
			if count > 0 {
				if selected != "" && selected != addr {
					return "", false
				}
				selected = addr
				break
			}
		}
	}
	return selected, selected != ""
}

// publishQuartermasterHints renews this leader's lease on Quartermaster's last
// answer. The answer has no age limit; the lease only ends this leader's
// contribution when the leader stops renewing it.
func (pm *PeerManager) publishQuartermasterHints() {
	pm.mu.RLock()
	hints := make(map[string]PeerHint, len(pm.quartermasterHints))
	for clusterID, hint := range pm.quartermasterHints {
		hints[clusterID] = hint
	}
	pm.mu.RUnlock()
	if pm.cache == nil {
		if err := pm.loadPeerAddressesFromRedis(); err != nil {
			pm.logger.WithError(err).Warn("Failed to reconcile local federation peers")
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := pm.cache.PublishPeerHints(ctx, pm.quartermasterContributorID(), hints); err != nil {
		pm.logger.WithError(err).Warn("Failed to publish authoritative Quartermaster peer snapshot")
	}
}

// loadPeerAddressesFromRedis reconciles leased Quartermaster authority with non-expiring active
// stream memberships. A leader uses its exact in-memory membership snapshot; non-leaders read the
// same authoritative Redis hash so GetPeerAddr remains available on every replica.
func (pm *PeerManager) loadPeerAddressesFromRedis() error {
	if pm.cache == nil {
		pm.mu.Lock()
		toConnect := pm.reconcilePeerHintsLocked(pm.localPeerHintsLocked())
		pm.mu.Unlock()
		pm.connectAuthorityPeers(toConnect)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	addrs, err := pm.cache.GetPeerAddresses(ctx)
	if err != nil {
		return fmt.Errorf("load leased peer addresses: %w", err)
	}
	if pm.reconcileLeaderPeerHints(addrs) {
		return nil
	}

	memberships, loadErr := pm.cache.LoadAllStreamPeerMemberships(ctx)
	if loadErr != nil {
		return fmt.Errorf("load active stream peer addresses: %w", loadErr)
	}
	membershipHints := peerHintsFromMemberships(memberships)
	mergePeerHintMaps(membershipHints, addrs)

	pm.reconcileLoadedPeerHints(membershipHints, addrs)
	return nil
}

// reconcileLeaderPeerHints merges externally loaded leases with current process-local membership
// and applies the resulting authority without releasing pm.mu between recomputation and mutation.
func (pm *PeerManager) reconcileLeaderPeerHints(external map[string]PeerHint) bool {
	pm.mu.Lock()
	if !pm.isLeader {
		pm.mu.Unlock()
		return false
	}
	hints := pm.localPeerHintsLocked()
	mergePeerHintMaps(hints, external)
	toConnect := pm.reconcilePeerHintsLocked(hints)
	pm.mu.Unlock()
	pm.connectAuthorityPeers(toConnect)
	return true
}

func (pm *PeerManager) reconcileLoadedPeerHints(membershipHints, external map[string]PeerHint) {
	pm.mu.Lock()
	if pm.isLeader {
		// Leadership changed during Redis I/O. Discard the external membership snapshot rather than
		// applying it over the leader's newer process-local tracking state.
		membershipHints = pm.localPeerHintsLocked()
		mergePeerHintMaps(membershipHints, external)
	}
	toConnect := pm.reconcilePeerHintsLocked(membershipHints)
	pm.mu.Unlock()
	pm.connectAuthorityPeers(toConnect)
}

func peerHintsFromMemberships(memberships map[string]StreamPeerMembership) map[string]PeerHint {
	hints := make(map[string]PeerHint)
	addresses := make(map[string]map[string]bool)
	cells := make(map[string]map[string]bool)
	tenants := make(map[string]map[string]bool)
	for _, membership := range memberships {
		if !membership.Active {
			continue
		}
		for _, peer := range membership.Peers {
			hint := hints[peer.ClusterID]
			hint.AlwaysOn = hint.AlwaysOn || peer.AlwaysOn
			if addresses[peer.ClusterID] == nil {
				addresses[peer.ClusterID] = make(map[string]bool)
			}
			addresses[peer.ClusterID][peer.Addr] = true
			if peer.ControlCellID != "" {
				if cells[peer.ClusterID] == nil {
					cells[peer.ClusterID] = make(map[string]bool)
				}
				cells[peer.ClusterID][peer.ControlCellID] = true
			}
			if tenants[peer.ClusterID] == nil {
				tenants[peer.ClusterID] = make(map[string]bool)
			}
			tenants[peer.ClusterID][membership.TenantID] = true
			hints[peer.ClusterID] = hint
		}
	}
	for clusterID, hint := range hints {
		if len(addresses[clusterID]) != 1 {
			// Publisher revisions order source ownership, not Quartermaster topology. Conflicting
			// captured endpoints contribute no address authority; a current leased Quartermaster
			// hint may still supply the peer when maps are merged by the caller.
			delete(hints, clusterID)
			continue
		}
		hint.Tenants = make([]string, 0, len(tenants[clusterID]))
		for tenantID := range tenants[clusterID] {
			hint.Tenants = append(hint.Tenants, tenantID)
		}
		slices.Sort(hint.Tenants)
		for addr := range addresses[clusterID] {
			hint.Addr = addr
		}
		// The control cell is carried only when the memberships agree on one.
		if len(cells[clusterID]) == 1 {
			for cellID := range cells[clusterID] {
				hint.ControlCellID = cellID
			}
		}
		hints[clusterID] = hint
	}
	return hints
}

func mergePeerHintMaps(target, incoming map[string]PeerHint) {
	for clusterID, next := range incoming {
		current, exists := target[clusterID]
		currentUnrestricted := exists && current.AlwaysOn && len(current.Tenants) == 0
		nextUnrestricted := next.AlwaysOn && len(next.Tenants) == 0
		if !exists || next.AlwaysOn || !current.AlwaysOn {
			current.Addr = next.Addr
			current.Addrs = next.Addrs
			current.ControlCellID = next.ControlCellID
		}
		current.AlwaysOn = current.AlwaysOn || next.AlwaysOn
		if currentUnrestricted {
			// Empty tenant scope on an always-on authority means unrestricted.
		} else if nextUnrestricted {
			current.Tenants = nil
		} else {
			tenantSet := make(map[string]bool, len(current.Tenants)+len(next.Tenants))
			for _, tenantID := range current.Tenants {
				if tenantID != "" {
					tenantSet[tenantID] = true
				}
			}
			for _, tenantID := range next.Tenants {
				if tenantID != "" {
					tenantSet[tenantID] = true
				}
			}
			current.Tenants = current.Tenants[:0]
			for tenantID := range tenantSet {
				current.Tenants = append(current.Tenants, tenantID)
			}
			slices.Sort(current.Tenants)
		}
		target[clusterID] = current
	}
}

func (pm *PeerManager) reconcilePeerHintsLocked(hints map[string]PeerHint) []peerConnectRequest {
	toConnect := make([]peerConnectRequest, 0)
	for clusterID, hint := range hints {
		if clusterID == pm.clusterID {
			continue
		}
		lifecycle := peerStreamScoped
		if hint.AlwaysOn {
			lifecycle = peerAlwaysOn
		}
		if existing := pm.peers[clusterID]; existing != nil {
			existing.controlCellID = hint.ControlCellID
			existing.addrs = peerReplicaAddrs(hint.Addr, hint.Addrs)
			if existing.addr != hint.Addr {
				existing.addr = hint.Addr
				if existing.cancel != nil {
					existing.cancel()
				}
			}
			replacePeerTenants(existing, hint.Tenants)
			existing.lifecycle = lifecycle
			existing.lastRefresh = time.Now()
			if pm.isLeader {
				if request, reserved := pm.reservePeerRunnerLocked(clusterID, existing); reserved {
					toConnect = append(toConnect, request)
				}
			}
			continue
		}
		ps := &peerState{addr: hint.Addr, addrs: peerReplicaAddrs(hint.Addr, hint.Addrs), controlCellID: hint.ControlCellID, lifecycle: lifecycle, lastRefresh: time.Now()}
		replacePeerTenants(ps, hint.Tenants)
		pm.peers[clusterID] = ps
		if pm.isLeader {
			if request, reserved := pm.reservePeerRunnerLocked(clusterID, ps); reserved {
				toConnect = append(toConnect, request)
			}
		}
	}
	for clusterID, ps := range pm.peers {
		if _, present := hints[clusterID]; present {
			continue
		}
		if ps.cancel != nil {
			ps.cancel()
		}
		delete(pm.peers, clusterID)
		pm.logger.WithField("peer_cluster", clusterID).Info("Removed peer whose authority lease expired or was revoked")
	}
	return toConnect
}

// importAdmissionPeerHintsLocked adds the peers carried by one admission obligation without
// replacing unrelated authority. The caller holds pm.mu across membership mutation, authority
// recomputation, and peer mutation, so an older import cannot apply a stale endpoint snapshot.
func (pm *PeerManager) importAdmissionPeerHintsLocked(hints map[string]PeerHint) []peerConnectRequest {
	// The obligation's address is discovery input, not perpetual endpoint authority. Resolve every
	// touched cluster from the complete active membership set. Conflicting captured addresses are
	// omitted unless current leased Quartermaster authority resolves them.
	touched := make([]string, 0, len(hints))
	for clusterID := range hints {
		touched = append(touched, clusterID)
	}
	authoritative := pm.localPeerHintsLocked()
	for clusterID := range hints {
		if hint, ok := authoritative[clusterID]; ok {
			hints[clusterID] = hint
		} else {
			delete(hints, clusterID)
		}
	}
	for _, clusterID := range touched {
		if _, resolved := hints[clusterID]; resolved {
			continue
		}
		if existing := pm.peers[clusterID]; existing != nil {
			if existing.cancel != nil {
				existing.cancel()
			}
			delete(pm.peers, clusterID)
		}
	}
	toConnect := make([]peerConnectRequest, 0, len(hints))
	for clusterID, hint := range hints {
		lifecycle := peerStreamScoped
		if hint.AlwaysOn {
			lifecycle = peerAlwaysOn
		}
		if existing := pm.peers[clusterID]; existing != nil {
			if existing.lifecycle != peerAlwaysOn || lifecycle == peerAlwaysOn {
				existing.controlCellID = hint.ControlCellID
				existing.addrs = peerReplicaAddrs(hint.Addr, hint.Addrs)
				if existing.addr != hint.Addr {
					existing.addr = hint.Addr
					if existing.cancel != nil {
						existing.cancel()
					}
				}
			}
			if existing.lifecycle != peerAlwaysOn {
				existing.lifecycle = lifecycle
			}
			if existing.lifecycle != peerAlwaysOn || len(existing.tenantIDs) != 0 {
				for _, tenantID := range hint.Tenants {
					if !peerHasTenant(existing, tenantID) {
						if existing.tenantSet == nil {
							replacePeerTenants(existing, existing.tenantIDs)
						}
						existing.tenantIDs = append(existing.tenantIDs, tenantID)
						existing.tenantSet[tenantID] = struct{}{}
					}
				}
			}
			existing.lastRefresh = time.Now()
			if pm.isLeader {
				if request, reserved := pm.reservePeerRunnerLocked(clusterID, existing); reserved {
					toConnect = append(toConnect, request)
				}
			}
			continue
		}
		state := &peerState{addr: hint.Addr, addrs: peerReplicaAddrs(hint.Addr, hint.Addrs), controlCellID: hint.ControlCellID, lifecycle: lifecycle, lastRefresh: time.Now()}
		replacePeerTenants(state, hint.Tenants)
		pm.peers[clusterID] = state
		if pm.isLeader {
			if request, reserved := pm.reservePeerRunnerLocked(clusterID, state); reserved {
				toConnect = append(toConnect, request)
			}
		}
	}
	return toConnect
}

// servedLocally reports whether a peer entry is a virtual cluster this cell
// controls. This Foghorn serves it: its federation address is our own and the
// server refuses a PeerChannel to its own cluster, so it never gets a runner or
// a connection. The entry stays for address and control-cell lookups.
func (pm *PeerManager) servedLocally(ps *peerState) bool {
	return ps != nil && strings.TrimSpace(ps.controlCellID) == pm.clusterID
}

func (pm *PeerManager) reservePeerRunnerLocked(clusterID string, ps *peerState) (peerConnectRequest, bool) {
	if ps.connected || ps.runnerToken != 0 {
		return peerConnectRequest{}, false
	}
	if pm.servedLocally(ps) {
		return peerConnectRequest{}, false
	}
	pm.nextPeerRunnerToken++
	if pm.nextPeerRunnerToken == 0 {
		pm.nextPeerRunnerToken++
	}
	ps.runnerToken = pm.nextPeerRunnerToken
	return peerConnectRequest{clusterID: clusterID, state: ps, token: ps.runnerToken}, true
}

func (pm *PeerManager) connectAuthorityPeers(peers []peerConnectRequest) {
	for _, peer := range peers {
		go pm.connectPeer(peer)
	}
}

// connectPeer opens a PeerChannel to the given peer and runs the receive loop.
func (pm *PeerManager) connectPeer(request peerConnectRequest) {
	clusterID, ps, token := request.clusterID, request.state, request.token
	defer pm.releasePeerRunner(request)
	if pm.pool == nil {
		pm.logger.WithField("peer_cluster", clusterID).Warn("Skipping peer connect: foghorn pool is nil")
		return
	}
	backoff := pm.reconnectBackoff
	if backoff <= 0 {
		backoff = peerReconnectBackoff
	}
	// The channel may terminate on any replica of the peer's cell: whichever
	// replica receives it writes the advertisements to the cell's shared
	// state. A lost or refused channel moves to the next replica at once, so
	// one stopped replica never cuts this cell's advertisements off; the
	// backoff paces only a pass in which every replica failed.
	nextReplica, failuresInRow := 0, 0
	retry := func(addrCount int) {
		failuresInRow++
		if failuresInRow < addrCount {
			time.Sleep(peerReplicaFailoverDelay)
			return
		}
		failuresInRow = 0
		time.Sleep(backoff)
	}

	for {
		select {
		case <-pm.done:
			return
		default:
		}

		ctx, cancel := context.WithCancel(context.Background())

		pm.mu.Lock()
		current, ok := pm.peers[clusterID]
		if !ok || current != ps || ps.runnerToken != token {
			pm.mu.Unlock()
			cancel()
			return
		}
		ps.cancel = cancel
		addrs := peerReplicaAddrs(ps.addr, ps.addrs)
		pm.mu.Unlock()
		addr := addrs[nextReplica%len(addrs)]
		nextReplica++

		client, err := pm.pool.GetOrCreate(clusterID, addr)
		if err != nil {
			pm.logger.WithError(err).WithFields(logging.Fields{"peer_cluster": clusterID, "peer_addr": addr}).Warn("Failed to get Foghorn client for peer")
			cancel()
			retry(len(addrs))
			continue
		}

		stream, err := client.OpenPeerChannel(ctx)
		if err != nil {
			pm.logger.WithError(err).WithFields(logging.Fields{"peer_cluster": clusterID, "peer_addr": addr}).Warn("Failed to open PeerChannel; trying the peer cell's next replica")
			cancel()
			retry(len(addrs))
			continue
		}
		failuresInRow = 0

		pm.mu.Lock()
		current, ok = pm.peers[clusterID]
		if !ok || current != ps || ps.runnerToken != token || ctx.Err() != nil {
			pm.mu.Unlock()
			cancel()
			continue
		}
		ps.stream = stream
		if ps.mailbox == nil {
			ps.mailbox = newPeerMailbox()
		}
		// Of what an earlier connection left here only the ends of streams are
		// still true, and only for a peer that still carries their tenant.
		ps.mailbox.keepRemovals()
		ps.mailbox.retainTenants(func(tenantID string) bool {
			if len(ps.tenantIDs) == 0 {
				return ps.lifecycle != peerStreamScoped
			}
			return peerHasTenant(ps, tenantID)
		})
		ps.connected = true
		mailbox := ps.mailbox
		pm.mu.Unlock()
		pm.publishPeerConnectivity()

		// One writer goroutine per connection. Every producer — the leader push
		// loops and the trigger-path BroadcastStreamLifecycle — enqueues into
		// the mailbox; only this goroutine calls stream.Send. That keeps gRPC Sends
		// non-concurrent and stops a wedged peer from stalling a producer that
		// holds pm.mu.
		written := make(chan struct{})
		go func() {
			defer close(written)
			pm.peerWriteLoop(ctx, clusterID, mailbox, stream, cancel)
		}()

		pm.logger.WithFields(logging.Fields{"peer_cluster": clusterID, "peer_addr": addr}).Info("PeerChannel connected")
		pm.emitFederationEvent(&ipcpb.FederationEventData{
			EventType:   ipcpb.FederationEventType_PEER_CONNECTED,
			PeerCluster: &clusterID,
		})
		pm.advertiseToConnectedPeer(clusterID, ps)

		// Receive loop — processes incoming messages until the stream closes
		pm.recvLoop(clusterID, stream)

		cancel() // also ends peerWriteLoop, which must be done with the mailbox before the next connection
		<-written
		pm.mu.Lock()
		current, ok = pm.peers[clusterID]
		owned := ok && current == ps && ps.runnerToken == token
		if owned {
			ps.connected = false
			ps.stream = nil
		}
		pm.mu.Unlock()
		if owned {
			pm.publishPeerConnectivity()
		}

		if !owned {
			return
		}

		pm.logger.WithFields(logging.Fields{"peer_cluster": clusterID, "peer_addr": addr}).Info("PeerChannel disconnected; reconnecting through the peer cell's next replica")
		pm.emitFederationEvent(&ipcpb.FederationEventData{
			EventType:   ipcpb.FederationEventType_PEER_DISCONNECTED,
			PeerCluster: &clusterID,
		})
		retry(len(addrs))
	}
}

func (pm *PeerManager) releasePeerRunner(request peerConnectRequest) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	current := pm.peers[request.clusterID]
	if current != request.state || current.runnerToken != request.token {
		return
	}
	if current.cancel != nil {
		current.cancel()
	}
	current.cancel = nil
	current.connected = false
	current.stream = nil
	current.runnerToken = 0
}

func (pm *PeerManager) touchPool(clusterID string) {
	if pm.pool != nil {
		pm.pool.Touch(clusterID)
	}
}

// touchConnectedPeers keeps the pool from evicting a live PeerChannel for
// inactivity. The pool ages entries by last use and cannot see that a stream is
// still open on the connection, so a cluster with nothing to advertise would
// have its channel closed under it and would then be disconnected for a
// reconnect backoff at exactly the moment its first stream goes live.
func (pm *PeerManager) touchConnectedPeers() {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	for peerID, ps := range pm.peers {
		if ps.connected && ps.stream != nil {
			pm.touchPool(peerID)
		}
	}
}

// enqueue hands a frame to a peer's writer goroutine without blocking. Callers
// may hold pm.mu (R or W). Producers must never call stream.Send directly — the
// single-writer invariant is what keeps gRPC Sends non-concurrent and keeps a
// backpressured peer from stalling the leader loop.
//
// A frame waiting for a slow peer is replaced by a newer one about the same
// stream and never by one about another stream (peerMailbox).
func (pm *PeerManager) enqueue(ps *peerState, msg *foghornfederationpb.PeerMessage) bool {
	if !ps.connected || ps.mailbox == nil {
		return false
	}
	ps.mailbox.put(msg)
	return true
}

// peerWriteLoop is the sole sender on a peer's stream. It drains the mailbox
// until the connection context is cancelled or a Send fails; a Send failure
// cancels the context so recvLoop unwinds and connectPeer reconnects. The frame
// that failed goes back into the mailbox, where the reconnect decides about it.
func (pm *PeerManager) peerWriteLoop(ctx context.Context, peerID string, mailbox *peerMailbox, stream foghornfederationpb.FoghornFederation_PeerChannelClient, cancel context.CancelFunc) {
	for msg := mailbox.next(ctx); msg != nil; msg = mailbox.next(ctx) {
		if err := stream.Send(msg); err != nil {
			pm.logger.WithError(err).WithField("peer_cluster", peerID).Debug("peer writer Send failed; tearing down connection")
			mailbox.put(msg)
			cancel()
			return
		}
	}
}

// recvLoop drains the dialing side of PeerChannel. Nothing arrives on it:
// FederationServer.PeerChannel only ever receives, so the stream is used in one
// direction and every frame reaches the peer through the server handlers, which
// bind records to the channel's identity rather than to the payload's claim.
//
// It deliberately does no payload handling. A second copy of the handlers here
// would have to take the sending cluster from the payload rather than from the
// connection, and would drift out of step with the server-side tenant and
// attribution guards, as it already had. If a reply direction is ever added,
// route it through those handlers instead of reviving a parallel switch.
func (pm *PeerManager) recvLoop(peerClusterID string, stream foghornfederationpb.FoghornFederation_PeerChannelClient) {
	for {
		if _, err := stream.Recv(); err != nil {
			// The reconnect log that follows carries no cause; this is the only
			// record of why a channel ended.
			if !errors.Is(err, io.EOF) && status.Code(err) != codes.Canceled {
				pm.logger.WithError(err).WithField("peer_cluster", peerClusterID).Warn("PeerChannel ended")
			}
			return
		}
	}
}

func artifactTypeToString(t ipcpb.ArtifactEvent_ArtifactType) string {
	switch t {
	case ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP:
		return "clip"
	case ipcpb.ArtifactEvent_ARTIFACT_TYPE_DVR:
		return "dvr"
	case ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD:
		return "vod"
	default:
		return "clip"
	}
}

// NewDBArtifactTenantResolver returns an ArtifactTenantResolver backed by the
// foghorn.artifacts registry — the authority for artifact→tenant attribution.
func NewDBArtifactTenantResolver(db *sql.DB) func(ctx context.Context, hashes []string) (map[string]string, error) {
	return func(ctx context.Context, hashes []string) (map[string]string, error) {
		if db == nil || len(hashes) == 0 {
			return nil, nil
		}
		rows, err := foghorndb.New(db).ResolveArtifactTenants(ctx, hashes)
		if err != nil {
			return nil, err
		}
		tenants := make(map[string]string, len(hashes))
		for _, row := range rows {
			tenants[row.ArtifactHash] = row.TenantID
		}
		return tenants, nil
	}
}

// NewDBErasedTenants returns an ErasedTenants backed by the cell's erasures.
func NewDBErasedTenants(db *sql.DB) func(ctx context.Context, tenantIDs []string) ([]string, error) {
	return func(ctx context.Context, tenantIDs []string) ([]string, error) {
		return foghorndb.New(db).ListErasedTenants(ctx, tenantIDs)
	}
}

// resolveArtifactTenants batch-resolves artifact hashes to tenant ids via the
// configured registry resolver. Returns an empty map when no resolver is set
// or the lookup fails (callers then skip those ads).
func (pm *PeerManager) resolveArtifactTenants(hashes []string) map[string]string {
	if len(hashes) == 0 || pm.artifactTenantResolver == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tenants, err := pm.artifactTenantResolver(ctx, hashes)
	if err != nil {
		pm.logger.WithError(err).Warn("pushArtifacts: artifact tenant registry lookup failed")
		return nil
	}
	return tenants
}

// shouldLogUnresolvedAd throttles the per-cycle skip warning: the ad loop runs
// every 30s and an unattributable artifact stays unattributable, so log each
// hash at most once an hour.
func (pm *PeerManager) shouldLogUnresolvedAd(hash string) bool {
	const logInterval = time.Hour
	now := time.Now()
	pm.unresolvedAdMu.Lock()
	defer pm.unresolvedAdMu.Unlock()
	if last, ok := pm.unresolvedAdLogged[hash]; ok && now.Sub(last) < logInterval {
		return false
	}
	// Drop stale entries so the map doesn't grow with long-evicted artifacts.
	for h, last := range pm.unresolvedAdLogged {
		if now.Sub(last) >= logInterval {
			delete(pm.unresolvedAdLogged, h)
		}
	}
	pm.unresolvedAdLogged[hash] = now
	return true
}

// pushArtifacts sends an ArtifactAdvertisement with all hot artifacts across all
// local edge nodes to connected peers. Sent every 30s. Artifact hashes are opaque
// identifiers — the receiving cluster only uses them when it has a matching
// authenticated playback request through Commodore.
func (pm *PeerManager) pushArtifacts() {
	sm := state.DefaultManager()
	if sm == nil {
		return
	}

	snapshot := sm.GetBalancerSnapshotAtomic()
	if snapshot == nil {
		return
	}

	// Pass 1: collect candidate ads.
	type pendingAd struct {
		loc        *foghornfederationpb.ArtifactLocation
		streamName string
		clusterID  string
	}
	var pending []pendingAd
	var hashes []string
	for _, snap := range snapshot.Nodes {
		if !snap.IsActive {
			continue
		}
		ns := sm.GetNodeState(snap.NodeID)
		if ns == nil || len(ns.Artifacts) == 0 {
			continue
		}
		for _, a := range ns.Artifacts {
			hashes = append(hashes, a.ClipHash)
			pending = append(pending, pendingAd{
				streamName: a.StreamName,
				clusterID:  ns.ClusterID,
				loc: &foghornfederationpb.ArtifactLocation{
					ArtifactHash: a.ClipHash,
					ArtifactType: artifactTypeToString(a.ArtifactType),
					NodeId:       snap.NodeID,
					BaseUrl:      ns.BaseURL,
					SizeBytes:    a.SizeBytes,
					AccessCount:  uint32(a.AccessCount),
					LastAccessed: a.LastAccessed,
					GeoLat:       snap.GeoLatitude,
					GeoLon:       snap.GeoLongitude,
				},
			})
		}
	}

	// Pass 2: the artifact registry is the authority for artifact→tenant
	// attribution. The stream name beside a hash comes from the reporting node,
	// so it only attributes an artifact the registry does not know.
	registryTenants := pm.resolveArtifactTenants(hashes)
	registryRead := registryTenants != nil || pm.artifactTenantResolver == nil
	barred := make(map[[2]string]bool)

	var locs []*foghornfederationpb.ArtifactLocation
	for _, ad := range pending {
		ad.loc.TenantId = registryTenants[ad.loc.ArtifactHash]
		if ad.loc.TenantId == "" && registryRead && ad.streamName != "" {
			if ss := sm.GetStreamState(ad.streamName); ss != nil {
				ad.loc.TenantId = ss.TenantID
			}
		}
		if ad.loc.TenantId == "" {
			// Refuse to advertise an artifact we can't attribute to a
			// tenant — empty TenantId would otherwise broadcast hot
			// location across peers regardless of tenant scope.
			if pm.shouldLogUnresolvedAd(ad.loc.ArtifactHash) {
				pm.logger.WithFields(logging.Fields{
					"artifact_hash": ad.loc.ArtifactHash,
					"node_id":       ad.loc.NodeId,
					"stream_name":   ad.streamName,
				}).Warn("pushArtifacts: skipping ad with unresolved tenant; artifact registry has no tenant for this hash")
			}
			continue
		}
		// A peer sends the tenant's viewers to the advertised node.
		pair := [2]string{ad.clusterID, ad.loc.TenantId}
		if _, checked := barred[pair]; !checked {
			barred[pair] = control.ClusterBarredFromTenant(context.Background(), ad.clusterID, ad.loc.TenantId)
		}
		if barred[pair] {
			continue
		}
		locs = append(locs, ad.loc)
	}

	if len(locs) == 0 {
		return
	}

	pm.mu.RLock()
	defer pm.mu.RUnlock()

	ts := time.Now().Unix()
	for peerID, ps := range pm.peers {
		if !ps.connected || ps.stream == nil {
			continue
		}
		var peerLocs []*foghornfederationpb.ArtifactLocation
		for _, loc := range locs {
			// Empty-scope peers (no tenant filter) accept everything; tenant-
			// scoped peers only see ads for tenants they're entitled to.
			// Empty TenantId was filtered upstream — guard here too so a
			// malformed loc can't leak across peers.
			if loc.TenantId == "" {
				continue
			}
			if len(ps.tenantIDs) == 0 || peerHasTenant(ps, loc.TenantId) {
				peerLocs = append(peerLocs, loc)
			}
		}
		if len(peerLocs) == 0 {
			continue
		}
		msg := &foghornfederationpb.PeerMessage{
			ClusterId: pm.clusterID,
			Payload: &foghornfederationpb.PeerMessage_ArtifactAd{
				ArtifactAd: &foghornfederationpb.ArtifactAdvertisement{
					Artifacts: peerLocs,
					Timestamp: ts,
				},
			},
		}
		pm.touchPool(peerID)
		pm.enqueue(ps, msg)
	}
}

// lookupDVRRecordingNodes returns a stream_internal_name -> node_id
// map for streams in the supplied set that have an active DVR
// recording. Active = artifact_type='dvr' AND status IN
// (requested,starting,recording), recording node = the
// non-orphaned artifact_nodes row (mirrors ResolveDVRArtifactDispatch's
// invariant: exactly one non-orphaned row while status is active).
//
// Empty result when DB unavailable or query fails — federation ad
// emission proceeds without dvr_recording_node_id and receiving
// clusters fall through to their normal STREAM_SOURCE dvr+ branch.
func (pm *PeerManager) lookupDVRRecordingNodes(names []string) map[string]string {
	if len(names) == 0 {
		return nil
	}
	db := control.GetDB()
	if db == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rows, err := foghorndb.New(db).ResolveActiveDVRNodes(ctx, names)
	if err != nil {
		pm.logger.WithError(err).Debug("DVR recording-node lookup for ad batch failed")
		return nil
	}
	out := make(map[string]string, len(names))
	for _, row := range rows {
		streamName, nodeID := row.StreamInternalName.String, row.NodeID
		if existing, ok := out[streamName]; ok && existing != nodeID {
			// Should be impossible per ResolveDVRArtifactDispatch's
			// single-recording-node invariant; skip extras to stay
			// deterministic.
			continue
		}
		out[streamName] = nodeID
	}
	return out
}

// pushStreamAds broadcasts a StreamAdvertisement per live stream to all connected
// peers every 5s. Each advertisement carries the full edge list for that stream,
// enabling peers to build an Adj-RIB-In that replaces Commodore + QueryStream RPCs.
func (pm *PeerManager) pushStreamAds() {
	sm := state.DefaultManager()
	if sm == nil {
		return
	}
	messages, live, ok := pm.currentStreamAds(sm)
	if !ok {
		return
	}
	if live == 0 {
		// Two things still have to happen on a tick that advertises nothing.
		// The live-lifecycle refresh reads stream state, not the balancer
		// snapshot, so a stream whose node has dropped out of the snapshot is
		// still live and still owes its peers a TTL refresh. And the connection
		// pool evicts by idle time, so a cluster that advertises nothing for
		// MaxIdleTime loses the PeerChannel underneath it.
		pm.mu.RLock()
		pm.refreshRemoteLiveStreams(sm, "")
		pm.mu.RUnlock()
		pm.touchConnectedPeers()
		return
	}

	pm.mu.RLock()
	defer pm.mu.RUnlock()
	pm.sendStreamAdsLocked(messages)
	pm.refreshRemoteLiveStreams(sm, "")
}

// advertiseToConnectedPeer sends a peer whose channel just connected this
// cell's current stream advertisements and live-lifecycle refresh, instead of
// leaving it to the next periodic push. A channel connects when this replica
// takes over leadership from one that died, and the peer's evidence of this
// cell's streams is by then as old as the lease expiry plus the takeover poll;
// waiting out another push interval could let that evidence lapse and turn
// the peer's viewers away while the streams are live here.
func (pm *PeerManager) advertiseToConnectedPeer(peerID string, ps *peerState) {
	sm := state.DefaultManager()
	if sm == nil {
		return
	}
	messages, _, ok := pm.currentStreamAds(sm)
	if !ok {
		return
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if !pm.isLeader || pm.peers[peerID] != ps || !ps.connected || ps.stream == nil {
		return
	}
	pm.sendStreamAdsToPeerLocked(peerID, ps, messages)
	pm.refreshRemoteLiveStreams(sm, peerID)
}

// currentStreamAds builds the advertisement of every live stream in the
// balancer snapshot. live counts the live streams found, including any whose
// advertisement has no contributing edge; ok is false when there is no
// snapshot to advertise from.
func (pm *PeerManager) currentStreamAds(sm *state.StreamStateManager) (messages []*foghornfederationpb.PeerMessage, live int, ok bool) {
	snapshot := sm.GetBalancerSnapshotAtomic()
	if snapshot == nil {
		return nil, 0, false
	}

	sources := make(map[string]control.StreamEntry)
	if registry := control.StreamRegistryInstance; registry != nil {
		for _, entry := range registry.Snapshot() {
			sources[entry.InternalName] = entry
		}
	}

	var streamNames []string
	seen := make(map[string]bool)
	for _, snap := range snapshot.Nodes {
		if !snap.IsActive || len(snap.Streams) == 0 || sm.GetNodeState(snap.NodeID) == nil {
			continue
		}
		for streamName := range snap.Streams {
			if seen[streamName] {
				continue
			}
			seen[streamName] = true
			if ss := sm.GetStreamState(streamName); ss != nil && ss.Status == "live" {
				streamNames = append(streamNames, streamName)
			}
		}
	}

	// Look up the recording node for any stream that has an active
	// DVR. One query per ad batch — cheaper than per-stream. Receiver
	// clusters stash this on the federated Location so cross-cluster
	// STREAM_SOURCE dvr+<hash> can arrange a DTSC pull from the
	// recording origin.
	dvrRecordingNodes := pm.lookupDVRRecordingNodes(streamNames)

	now := time.Now()
	messages = make([]*foghornfederationpb.PeerMessage, 0, len(streamNames))
	for _, name := range streamNames {
		ad := pm.buildStreamAd(sm, snapshot, name, sources[name], now)
		if ad == nil {
			continue
		}
		ad.DvrRecordingNodeId = dvrRecordingNodes[name]
		ad.DvrRecordingClusterId = control.LocalRelaySource(ad.DvrRecordingNodeId).ClusterID
		messages = append(messages, pm.streamAdMessage(ad))
	}
	for name, entry := range sources {
		loc, found := entry.LocalLocation(pm.controlCellID)
		if !found || loc.SourceLeaseEpoch <= 0 || seen[name] {
			continue
		}
		ad := &foghornfederationpb.StreamAdvertisement{InternalName: name, TenantId: entry.TenantID, PlaybackId: entry.PlaybackID,
			OriginClusterId: entry.OriginClusterID, ControlCellId: pm.controlCellID, Timestamp: now.Unix()}
		stampPublisherAdvertisement(ad, entry, pm.controlCellID)
		messages = append(messages, pm.streamAdMessage(ad))
	}
	return messages, len(streamNames), true
}

// buildStreamAd builds the advertisement for one live stream from the balancer
// snapshot: one edge per active node holding a live instance for the stream's
// tenant. entry is the stream's registry source entry, zero when unknown. It
// returns nil when the stream is not live or no node contributes an edge. The
// periodic push and the immediate origin-presence push both build through here,
// so an advertisement's content never depends on which path sent it.
func (pm *PeerManager) buildStreamAd(sm *state.StreamStateManager, snapshot *state.BalancerSnapshot, internalName string, entry control.StreamEntry, now time.Time) *foghornfederationpb.StreamAdvertisement {
	ss := sm.GetStreamState(internalName)
	if ss == nil || ss.Status != "live" {
		return nil
	}
	instances := sm.GetStreamInstances(internalName)
	originClusterID := pm.clusterID
	var edges []*foghornfederationpb.PeerStreamEdge
	for _, snap := range snapshot.Nodes {
		if !snap.IsActive {
			continue
		}
		if _, carries := snap.Streams[internalName]; !carries {
			continue
		}
		ns := sm.GetNodeState(snap.NodeID)
		if ns == nil {
			continue
		}
		instance, known := instances[snap.NodeID]
		if !known || instance.TenantID != ss.TenantID || instance.Status != "live" {
			continue
		}
		isOrigin := instance.Inputs > 0 && !instance.Replicated
		sourceStreamName := internalName
		if entry.TenantID == ss.TenantID && entry.IngestMode != 0 {
			sourceStreamName = control.RuntimeNameForEntryNode(entry, pm.controlCellID, snap.NodeID)
		} else if strings.Contains(ss.StreamName, "+") {
			sourceStreamName = control.MistSourceNameFromObservedStream(ss.StreamName)
		}
		if entry.TenantID == ss.TenantID && entry.OriginClusterID != "" {
			originClusterID = entry.OriginClusterID
		}
		var generation string
		var revision int64
		if isOrigin {
			generation, revision = confirmedPublisherBinding(entry, snap.NodeID, ss.TenantID, pm.clusterID)
		}
		if generation != "" && ns.ClusterID == "" {
			continue
		}

		var leaseEpoch int64
		var publisherRuntime string
		if generation != "" {
			leaseEpoch = confirmedPublisherEpoch(entry, snap.NodeID, ss.TenantID, pm.clusterID)
			publisherRuntime = confirmedPublisherRuntimeName(entry, snap.NodeID, ss.TenantID, pm.clusterID)
			if publisherRuntime != "" && instance.RuntimeName != publisherRuntime {
				continue
			}
		}
		var dtscURL string
		var dtscObservedAt int64
		if freshPlacementEvidence(snap.OutputsObservedAt, now) {
			dtscURL = playbackformat.ResolveFormat(snap.NodePlaybackFormats(), snap.Host, mist.FormatDTSC, sourceStreamName)
			if dtscURL != "" {
				dtscObservedAt = snap.OutputsObservedAt.Unix()
			}
		}
		sourceObservedAt := minPlacementExpiry(snap.LastHeartbeat, instance.LastUpdate)
		var sourceObservedSeconds int64
		if !sourceObservedAt.IsZero() {
			sourceObservedSeconds = sourceObservedAt.Unix()
		}
		edges = append(edges, &foghornfederationpb.PeerStreamEdge{
			NodeId:            snap.NodeID,
			BaseUrl:           ns.BaseURL,
			DtscUrl:           dtscURL,
			DtscObservedAt:    dtscObservedAt,
			SourceObservedAt:  sourceObservedSeconds,
			IsOrigin:          isOrigin,
			CpuPercent:        snap.CPU,
			ViewerCount:       uint32(sm.GetNodeActiveViewers(snap.NodeID)),
			GeoLat:            snap.GeoLatitude,
			GeoLon:            snap.GeoLongitude,
			BufferState:       instance.BufferState,
			Playable:          instance.Playable,
			RamUsed:           uint64(ns.RAMCurrent),
			RamMax:            uint64(ns.RAMMax),
			SourceGeneration:  generation,
			SourceLeaseEpoch:  leaseEpoch,
			SourceRuntimeName: publisherRuntime,
			SourceRevision:    revision,
			ClusterId:         ns.ClusterID,
		})
	}
	if len(edges) == 0 {
		return nil
	}
	ad := &foghornfederationpb.StreamAdvertisement{
		InternalName:    ss.InternalName,
		TenantId:        ss.TenantID,
		PlaybackId:      ss.PlaybackID,
		OriginClusterId: originClusterID,
		ControlCellId:   pm.controlCellID,
		IsLive:          true,
		Edges:           edges,
		Timestamp:       now.Unix(),
	}
	stampPublisherAdvertisement(ad, entry, pm.controlCellID)
	return ad
}

// stampPublisherAdvertisement carries the cell's publisher ownership on an
// advertisement: a fenced owner with its lease epoch, and a legacy owner (an
// outage admission, epoch 0) with its revision. Peers order a legacy owner
// against the fenced owner it replaced only by that revision
// (acceptPublisherAdvertisement), so an unstamped legacy owner never replaces a
// fenced one in a peer cell.
func stampPublisherAdvertisement(ad *foghornfederationpb.StreamAdvertisement, entry control.StreamEntry, cellID string) {
	loc, found := entry.LocalLocation(cellID)
	if !found || loc.SourceLeaseEpoch < 0 || loc.SourceGeneration == "" || loc.SourceRevision <= 0 || loc.OwnerNodeID == "" {
		return
	}
	ad.SourceLeaseEpoch, ad.SourceGeneration, ad.SourceRevision = loc.SourceLeaseEpoch, loc.SourceGeneration, loc.SourceRevision
	ad.SourceNodeId, ad.SourceClusterId, ad.SourceRuntimeName, ad.SourceActive = loc.OwnerNodeID, loc.SourceClusterID, loc.SourceRuntimeName, loc.SourceActive
	if ad.SourceClusterId == "" {
		ad.SourceClusterId = entry.OriginClusterID
	}
}

func (pm *PeerManager) streamAdMessage(ad *foghornfederationpb.StreamAdvertisement) *foghornfederationpb.PeerMessage {
	return &foghornfederationpb.PeerMessage{
		ClusterId: pm.clusterID,
		Payload:   &foghornfederationpb.PeerMessage_StreamAd{StreamAd: ad},
	}
}

// sendStreamAdsLocked offers each stream advertisement to every connected peer
// authorized for the stream's tenant and scope. Caller holds pm.mu (R or W).
func (pm *PeerManager) sendStreamAdsLocked(messages []*foghornfederationpb.PeerMessage) {
	for peerID, ps := range pm.peers {
		if !ps.connected || ps.stream == nil {
			continue
		}
		pm.sendStreamAdsToPeerLocked(peerID, ps, messages)
	}
}

// sendStreamAdsToPeerLocked offers each stream advertisement the peer is
// authorized for to that one connected peer. Caller holds pm.mu (R or W).
func (pm *PeerManager) sendStreamAdsToPeerLocked(peerID string, ps *peerState, messages []*foghornfederationpb.PeerMessage) {
	pm.touchPool(peerID)
	for _, msg := range messages {
		ad := msg.GetStreamAd()
		if ad == nil {
			continue
		}
		if !pm.shouldSendStreamToPeer(peerID, ps, ad.InternalName, ad.TenantId) {
			continue
		}
		pm.enqueue(ps, msg)
	}
}

// refreshRemoteLiveStreams re-broadcasts a live lifecycle event for every
// locally live tracked stream. A peer stores that record under a 30s TTL and
// reads it back to refuse a second publisher for the same stream, so without a
// periodic refresh the record expires and cross-cell duplicate-ingest dedup
// silently stops holding after the first half-minute of every stream. Deduped
// by internal name because the same stream may be live on several nodes.
// A non-empty only limits the refresh to that peer. Caller holds pm.mu (R or W).
func (pm *PeerManager) refreshRemoteLiveStreams(sm *state.StreamStateManager, only string) {
	seen := make(map[string]bool)
	now := time.Now().Unix()
	for _, ss := range sm.GetAllStreamStates() {
		if ss.Status != "live" || seen[ss.InternalName] {
			continue
		}
		membership, tracked := pm.streamMemberships[ss.InternalName]
		if !tracked || !membership.Active || membership.SourceRevision <= 0 {
			continue
		}
		if strings.TrimSpace(membership.TenantID) == "" || (ss.TenantID != "" && ss.TenantID != membership.TenantID) {
			pm.logger.WithField("internal_name", ss.InternalName).Warn("Withholding lifecycle refresh with missing or conflicting tenant ownership")
			continue
		}
		seen[ss.InternalName] = true
		lifecycle := &foghornfederationpb.PeerMessage{
			ClusterId: pm.clusterID,
			Payload: &foghornfederationpb.PeerMessage_StreamLifecycle{
				StreamLifecycle: &foghornfederationpb.StreamLifecycleEvent{
					InternalName:   ss.InternalName,
					TenantId:       membership.TenantID,
					ClusterId:      pm.clusterID,
					IsLive:         true,
					TimestampUnix:  now,
					SourceRevision: membership.SourceRevision,
				},
			},
		}
		for peerID, ps := range pm.peers {
			if (only != "" && peerID != only) || !ps.connected || ps.stream == nil {
				continue
			}
			if !pm.shouldSendStreamToPeer(peerID, ps, ss.InternalName, membership.TenantID) {
				continue
			}
			pm.enqueue(ps, lifecycle)
		}
	}
}

// checkReplicationCompletion broadcasts a live-destination hint once per pull.
// The source binding remains available for warm reuse and reconnect admission;
// local live status alone is not generation-bound first-media evidence.
func (pm *PeerManager) checkReplicationCompletion() {
	if control.StreamRegistryInstance == nil {
		return
	}
	sm := state.DefaultManager()
	if sm == nil {
		return
	}

	replications := control.StreamRegistryInstance.AllLocalReplications()
	if len(replications) == 0 {
		return
	}

	for streamName, locations := range replications {
		st := sm.GetStreamState(streamName)
		if st == nil || st.Status != "live" {
			continue
		}
		// StreamState is node telemetry; the tenant-scoped source registry owns
		// the public UUID. Retry observation if identity has not arrived yet.
		identity, identityErr := control.StreamRegistryInstance.ResolveSourceIdentity(context.Background(), st.TenantID, streamName)
		if identityErr != nil {
			continue
		}

		instances := sm.GetStreamInstances(streamName)
		for _, loc := range locations {
			destInstance, ok := instances[loc.DestNodeID]
			if !ok || destInstance.Status != "live" {
				continue
			}

			pull := loc.InboundPulls[loc.DestNodeID]
			if pull.DestinationObserved {
				continue
			}
			attemptID := pull.AttemptID
			if attemptID == "" {
				attemptID = "singleton:" + loc.DestNodeID
			}
			marked, err := control.StreamRegistryInstance.MarkInboundDestinationObserved(context.Background(), streamName, loc.DestNodeID, attemptID)
			if err != nil || !marked {
				continue
			}
			destinationClusterID := pull.DestClusterID
			if destinationClusterID == "" {
				destinationClusterID = pm.clusterID
			}
			nameCopy := streamName
			pm.broadcastToPeers(&foghornfederationpb.PeerMessage{
				ClusterId: pm.clusterID,
				Payload: &foghornfederationpb.PeerMessage_ReplicationEvent{
					ReplicationEvent: &foghornfederationpb.ReplicationEvent{
						StreamName:    nameCopy,
						NodeId:        loc.DestNodeID,
						ClusterId:     destinationClusterID,
						ControlCellId: pm.controlCellID,
						Available:     true,
						BaseUrl:       loc.DestNodeBaseURL,
					},
				},
			})
			pm.logger.WithField("stream", nameCopy).Info("Replication destination observed live")
			originClusterID := pull.SourceMediaClusterID
			if registryOrigin, ok := control.StreamRegistryInstance.OriginCluster(nameCopy); originClusterID == "" && ok {
				originClusterID = registryOrigin
			}
			pm.emitFederationEvent(originPullCompletedEvent(nameCopy, loc, originClusterID, identity.TenantID, identity.StreamID))
		}
	}
}

func originPullCompletedEvent(streamName string, loc control.Location, originClusterID, streamTenantID, streamID string) *ipcpb.FederationEventData {
	destNode := loc.DestNodeID
	sourceNode := loc.PullSourceNodeID
	// The stored pull URL carries this attempt's source credential. Federation
	// events are persisted and read back by operators, so only the base media
	// path travels with them, matching the sibling ORIGIN_PULL_ARRANGED emit.
	dtsc := control.SourcePullBaseURL(loc.PullDTSCURL)
	data := &ipcpb.FederationEventData{
		EventType:       ipcpb.FederationEventType_ORIGIN_PULL_COMPLETED,
		RemoteCluster:   loc.ReplicatingFrom,
		OriginClusterId: &originClusterID,
		StreamName:      &streamName,
		SourceNode:      &sourceNode,
		DestNode:        &destNode,
		DtscUrl:         &dtsc,
	}
	if tenantID := strings.TrimSpace(streamTenantID); tenantID != "" {
		data.StreamTenantId = &tenantID
	}
	if streamID != "" {
		data.StreamId = &streamID
	}
	return data
}

// broadcastToPeers sends a message to all connected peer channels. Used for
// replication-complete events — a best-effort loop-prevention hint (the
// receiver's RemoteReplication entry is a 5min TTL, never refreshed), so it
// rides the same mailbox as everything else.
func (pm *PeerManager) broadcastToPeers(msg *foghornfederationpb.PeerMessage) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	for _, ps := range pm.peers {
		if !ps.connected || ps.stream == nil {
			continue
		}
		pm.enqueue(ps, msg)
	}
}

// IsStreamLiveOnPeer checks Redis for a remote live stream entry.
// Returns the peer cluster ID if the stream is live elsewhere, or ("", false) if not.
// Fail-open: returns ("", false) on Redis errors so ingest is never blocked by cache issues.
func (pm *PeerManager) IsStreamLiveOnPeer(ctx context.Context, internalName, tenantID string) (string, bool) {
	if pm.cache == nil {
		return "", false
	}
	entry, err := pm.cache.GetRemoteLiveStream(ctx, tenantID, internalName)
	if err != nil || entry == nil {
		return "", false
	}
	if tenantID != "" && entry.TenantID != "" && entry.TenantID != tenantID {
		return "", false
	}
	return entry.ClusterID, true
}

// BroadcastStreamLifecycle notifies eligible peers that a stream went live or offline.
func (pm *PeerManager) BroadcastStreamLifecycle(ctx context.Context, internalName, tenantID string, sourceRevision int64, isLive bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sourceRevision <= 0 {
		return errors.New("federation stream lifecycle requires a positive source revision")
	}
	if strings.TrimSpace(tenantID) == "" {
		return errors.New("federation stream lifecycle requires tenant ownership")
	}
	msg := &foghornfederationpb.PeerMessage{
		ClusterId: pm.clusterID,
		Payload: &foghornfederationpb.PeerMessage_StreamLifecycle{
			StreamLifecycle: &foghornfederationpb.StreamLifecycleEvent{
				InternalName:   internalName,
				TenantId:       tenantID,
				ClusterId:      pm.clusterID,
				IsLive:         isLive,
				TimestampUnix:  time.Now().Unix(),
				SourceRevision: sourceRevision,
			},
		},
	}

	// Live events are refreshed every periodic tick. Receivers retain the offline revision fence
	// after removing the live marker so a delayed frame from an older channel cannot resurrect it.
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	// Locally served virtual clusters already see this cell's lifecycle; they
	// are never connected, so requiring them would fail every broadcast.
	if membership, tracked := pm.streamMemberships[internalName]; tracked && membership.TenantID != tenantID {
		return errors.New("federation stream lifecycle conflicts with tracked tenant ownership")
	}
	required := make(map[string]*peerState)
	for peerID, streams := range pm.streamPeers {
		if streams[internalName] && !pm.servedLocally(pm.peers[peerID]) {
			required[peerID] = pm.peers[peerID]
		}
	}
	for peerID, ps := range pm.peers {
		if ps.lifecycle == peerAlwaysOn && !pm.servedLocally(ps) && pm.shouldSendStreamToPeer(peerID, ps, internalName, tenantID) {
			required[peerID] = ps
		}
	}
	// Verification and enqueue share pm.mu: a disconnect cannot slip between TrackStream's
	// persisted requirement and this completion decision. A failed enqueue keeps the durable leg
	// pending; successfully queued lifecycle frames remain idempotent if a later peer also fails.
	for peerID, ps := range required {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ps == nil {
			if !isLive {
				delete(required, peerID)
				continue
			}
			return fmt.Errorf("required federation peer %s has no current authority lease", peerID)
		}
		if !pm.shouldSendStreamToPeer(peerID, ps, internalName, tenantID) {
			if !isLive {
				delete(required, peerID)
				continue
			}
			return fmt.Errorf("required federation peer %s is not authorized for tenant lifecycle", peerID)
		}
		if !ps.connected || ps.stream == nil || ps.mailbox == nil {
			return fmt.Errorf("required federation peer %s is not connected", peerID)
		}
	}
	for peerID, ps := range required {
		if !pm.enqueue(ps, msg) {
			return fmt.Errorf("required federation peer %s lifecycle mailbox is unavailable", peerID)
		}
	}
	return nil
}

func strPtr(s string) *string { return &s }
