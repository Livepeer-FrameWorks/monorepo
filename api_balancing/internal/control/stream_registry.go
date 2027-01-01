package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	pkgredis "github.com/Livepeer-FrameWorks/monorepo/pkg/redis"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
)

// IngestMode is a typed source stream ingest mode. The zero value is
// invalid on purpose: callers must pass a real mode, so the compiler
// catches any site that would silently default.
type IngestMode int

const (
	// IngestPush — RTMP/WHIP/SRT encoder pushes into Mist. Runtime name
	// is live+<internal_name>.
	IngestPush IngestMode = iota + 1
	// IngestPull — Mist pulls from a configured upstream URI. Runtime
	// name is pull+<internal_name>.
	IngestPull
	// IngestMistNative — managed Mist-native source applied by Foghorn
	// (file/playlist/exec). Runtime name is the bare <internal_name>.
	IngestMistNative
)

// String returns the wire string used in commodore.ResolveStreamContextResponse.ingest_mode.
func (m IngestMode) String() string {
	switch m {
	case IngestPush:
		return "push"
	case IngestPull:
		return "pull"
	case IngestMistNative:
		return "mist_native"
	default:
		return "invalid"
	}
}

// IngestModeFromWire converts the commodore proto string to a typed
// IngestMode. Returns 0 and an error for unknown / empty input so callers
// fail closed instead of silently defaulting.
func IngestModeFromWire(s string) (IngestMode, error) {
	switch strings.TrimSpace(s) {
	case "push":
		return IngestPush, nil
	case "pull":
		return IngestPull, nil
	case "mist_native":
		return IngestMistNative, nil
	case "":
		return 0, fmt.Errorf("ingest_mode is empty")
	default:
		return 0, fmt.Errorf("unknown ingest_mode %q", s)
	}
}

// RuntimeNameFor returns the Mist runtime stream name for an ingest mode
// plus concrete source-stream internal_name. An invalid (zero) mode
// returns the empty string instead of guessing, so a caller bug surfaces
// as a refused routing decision rather than a mis-routed stream.
func RuntimeNameFor(mode IngestMode, internalName string) string {
	internalName = strings.TrimSpace(internalName)
	switch mode {
	case IngestPush:
		return "live+" + internalName
	case IngestPull:
		return "pull+" + internalName
	case IngestMistNative:
		return internalName
	default:
		return ""
	}
}

// EdgeCandidate is one peer node that can serve a federated source.
// Subset of the federation StreamAdvertisement edge proto, kept registry-
// local so federation callers don't have to import federation types.
type EdgeCandidate struct {
	NodeID      string
	ClusterID   string
	BaseURL     string
	DTSCURL     string
	IsOrigin    bool
	CPUPercent  float64
	ViewerCount int32
	GeoLat      float64
	GeoLon      float64
	BufferState string
	Playable    bool
	// RAMUsed/RAMMax mirror the ad's ram fields. They fed the legacy remote-edge
	// scorer and currently have no consumer: cross-cell routing asks the peer's
	// placement service rather than scoring cached peer telemetry locally.
	RAMUsed           uint64
	RAMMax            uint64
	SourceGeneration  string
	SourceLeaseEpoch  int64
	SourceRuntimeName string
	SourceRevision    int64
	SourceObservedAt  int64
	DTSCObservedAt    int64
}

// Location is a per-cluster view of a stream — local or federated. Each
// stream has at most one Location per cluster ID: exactly one for the
// origin cluster (where it ingests) plus zero or more for clusters that
// are serving or pulling a copy.
type Location struct {
	ClusterID string
	// InboundPulls is destination-keyed; cleared attempts retain revision tombstones so
	// delayed HA snapshots cannot resurrect a pull or overwrite another destination.
	InboundPulls map[string]InboundPull
	// IsLiveNow reflects current liveness in this specific cluster.
	// For the local cluster, populated by read-through from
	// StreamStateManager. For peer clusters, populated from the most
	// recent StreamAdvertisement.IsLive.
	IsLiveNow bool
	// SourceNodes lists local node IDs holding the source buffer when
	// ClusterID is the local cluster. Empty for peer Locations.
	SourceNodes []string
	// EdgeCandidates lists peer-side nodes that can serve the stream
	// when ClusterID is a remote cluster. Empty for the local Location.
	EdgeCandidates []EdgeCandidate
	// AdTimestamp is the Unix-seconds time the most recent
	// StreamAdvertisement was received from this cluster (peer entries).
	AdTimestamp int64
	// ReplicatingFrom names a peer cluster ID when ClusterID is the
	// local cluster and we are pulling this stream from that peer.
	ReplicatingFrom string
	// PullDTSCURL is the DTSC URL returned by the source cluster's
	// NotifyOriginPull ack, used by /source to direct Mist to the
	// upstream source. Only set when ReplicatingFrom is non-empty.
	PullDTSCURL string
	// DestNodeID is the local edge node performing the inbound pull —
	// only meaningful when this Location is the local cluster and
	// ReplicatingFrom is non-empty.
	DestNodeID string
	// DestNodeBaseURL is the public base URL of DestNodeID, captured at
	// pull-arrange time so /balance can hand viewers a working endpoint
	// without re-querying StreamStateManager.
	DestNodeBaseURL string
	// PullSourceNodeID is the peer-cluster node we are pulling from.
	// Carried so the replication-completion sweeper can broadcast a
	// typed ReplicationEvent without re-resolving.
	PullSourceNodeID string
	// OutboundPullers lists peer clusters currently pulling this stream
	// FROM this Location. Only populated when this Location is the
	// origin (ClusterID == origin cluster).
	OutboundPullers []OutboundPull
	// OutboundRevision orders the complete outbound set, including an empty set.
	// It is independent of source ownership and Location.UpdatedAt.
	OutboundRevision uint64
	// UpdatedAt is the wall-clock time this Location was last refreshed.
	UpdatedAt time.Time

	// SourceActive is true between ProjectSource (the confirmed DB winner's
	// projection of an accepted PUSH_REWRITE on this cluster) and the matching
	// PUSH_INPUT_CLOSE / STREAM_END (or owner-unhealthy short-circuit). It is a
	// PROJECTION of the database's accept/reject decision, not an admission gate:
	// duplicate rejection is the DB's authority (MintIngestSession under the
	// stream-scoped advisory lock). Consumers READ it for routing/offline typing;
	// they never decide admission from it.
	SourceActive bool
	// SourceInactiveAt is the wall-clock time SourceActive flipped to
	// false. Zero when SourceActive is true. Used by the admission rule
	// to bound the resume window for diagnostics.
	SourceInactiveAt time.Time
	// SourceActiveSince is when the current (or last) source session was
	// first projected: the start of the publisher's session, which a
	// stream's reported start time follows.
	SourceActiveSince time.Time
	// OwnerNodeID is the local cluster's node that currently owns (or
	// last owned) the publisher session for this stream. Retained after
	// SourceActive flips to false so a same-node PUSH_REWRITE plans as a
	// resume. Empty until the first ProjectSource.
	OwnerNodeID string

	// SourceConnectorPID is the MistServer connector PID (X-PID) of the CURRENT
	// source session, stamped by ProjectSource. Diagnostic/identity metadata on the
	// projected source; the same-session admission decision it once gated is now the
	// DB's (MintIngestSession keys on node + start_trigger_uuid). Local-cluster only.
	SourceConnectorPID int64

	// SourceGeneration is the durable ingest-session id of the current push source. Source ownership
	// transitions use it as identity while SourceRevision supplies ordering. Pull ownership has no
	// ingest generation.
	SourceGeneration  string
	SourceLeaseEpoch  int64
	SourceRuntimeName string
	SourceClusterID   string
	AdvertisedSource  bool

	// SourceTriggerUUID is the Mist X-Trigger-UUID of the source's admitting PUSH_REWRITE trigger
	// execution — stable across THAT execution's blocking-trigger retries, but a distinct value for a
	// later reconnect's PUSH_REWRITE (it identifies a trigger firing, not the publisher connection's
	// lifetime). Stamped by ProjectSource. The DB folds it into MintIngestSession's uniqueness key
	// (node + start_trigger_uuid) so a re-fired admission is idempotent. Here it is projected identity
	// metadata. Empty for callers with no Mist trigger identity (pull sources, tests). Local only.
	SourceTriggerUUID string

	// SourceRevision orders push-source ownership transitions cluster-wide. It is drawn under the
	// stream advisory lock; Redis, changelog replay, and rehydration accept only the highest revision.
	// Pull ownership remains unversioned and merges by UpdatedAt.
	SourceRevision int64

	// RecordingNodeID is the node currently writing the active DVR
	// recording (foghorn.artifacts row with artifact_type='dvr' AND
	// status='recording') for this stream. Populated only when this
	// Location belongs to a peer cluster — federation advertisement
	// carries it. Receivers use it to construct
	// dtsc://<recording_node>/dvr+<hash> when arranging a
	// cross-cluster pull from STREAM_SOURCE dvr+. Empty when the
	// stream has no active DVR or when this is the local cluster's
	// Location (local recording is resolved via
	// ResolveDVRArtifactDispatch directly against DB).
	RecordingNodeID string
	// RecordingClusterID is that node's registered cluster, as its cell
	// advertised it. Cells that do not advertise it leave it empty.
	RecordingClusterID string
}

// OutboundPull describes one peer cluster that is pulling the stream
// from this Location.
type OutboundPull struct {
	TenantID             string
	AttemptID            string
	ConfiguredSource     bool
	SourceMediaClusterID string
	SourceGeneration     string
	SourceLeaseEpoch     int64
	SourceRuntimeName    string
	DestRuntimeName      string
	SourceRevision       int64
	DestClusterID        string
	DestNodeID           string
	SourceNodeID         string
	DTSCURL              string
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// StreamEntry is the registry's canonical view of a source stream. One
// entry per stream globally; per-cluster details (where it's live, peer
// edges, replication state) live in Locations.
type StreamEntry struct {
	StreamID        string
	TenantID        string
	PlaybackID      string
	InternalName    string // concrete Mist source name
	IngestMode      IngestMode
	RuntimeName     string // derived from IngestMode + InternalName (bare for native, live+/pull+ for push/pull)
	OriginClusterID string

	// Locations carries per-cluster details for this stream. Keyed by
	// cluster_id. Always has at least one entry once hydrated.
	Locations map[string]Location

	// Playback-auth identity, cached alongside routing so the live
	// PLAY_REWRITE resolve path can serve a stale-but-known entry (and its
	// auth decision) while Commodore is transiently unreachable.
	// RequiresAuthKnown distinguishes "public" (known false) from "never
	// hydrated the auth bit" so a consumer can fail closed on the latter.
	RequiresAuth      bool
	RequiresAuthKnown bool
	ClusterPeers      []*clusterpeerpb.TenantClusterPeer

	// HydratedAt is the time this entry was first filled from Commodore /
	// federation / sidecar snapshot.
	HydratedAt time.Time
}

// LocalLocation returns the Location for the registry's local cluster
// (the one passed to NewStreamRegistry). Returns zero value + false if no
// local location is registered yet.
func (e StreamEntry) LocalLocation(localClusterID string) (Location, bool) {
	loc, ok := e.Locations[localClusterID]
	return loc, ok
}

// FederatedLocations returns Locations for every cluster other than the
// local one. Useful for "which peers have this stream" queries.
func (e StreamEntry) FederatedLocations(localClusterID string) []Location {
	if len(e.Locations) == 0 {
		return nil
	}
	out := make([]Location, 0, len(e.Locations))
	for cid, loc := range e.Locations {
		if cid == localClusterID {
			continue
		}
		out = append(out, loc)
	}
	return out
}

// IsLiveAnywhere returns true if any cluster reports the stream live.
func (e StreamEntry) IsLiveAnywhere() bool {
	for _, loc := range e.Locations {
		if loc.IsLiveNow {
			return true
		}
	}
	return false
}

// ErrUnknownStream is returned when the registry has no entry matching the
// requested reference. Callers must NOT translate this into a push-default
// runtime name; the canonical response is to refuse the operation and emit
// a stream_registry.miss log so the missing site is visible.
var ErrUnknownStream = errors.New("stream_registry: unknown stream")

// ErrRegistryUnavailable is returned when no resolver can currently answer
// (e.g. Commodore client not yet connected). It is a TRANSIENT condition and
// deliberately distinct from ErrUnknownStream: the identity facade
// negative-caches authoritative not-found, and an unavailable resolver must
// never harden into a cached "doesn't exist".
var ErrRegistryUnavailable = errors.New("stream_registry: resolver unavailable")

// StreamRegistryInstance is the Foghorn-wide registry, wired at startup
// alongside CommodoreClient. Nil-checks at every call site so unit tests
// that don't install the registry still compile.
var StreamRegistryInstance *StreamRegistry

// SetStreamRegistry installs the package-level registry. Called from the
// Foghorn bootstrap once Commodore client + cluster ID are known.
func SetStreamRegistry(r *StreamRegistry) {
	StreamRegistryInstance = r
}

// streamRegistryCommodore is the minimal Commodore surface the registry
// needs. Keeping it as an interface lets tests substitute a fake without
// pulling in the whole grpc client.
type streamRegistryCommodore interface {
	ResolveStreamContext(ctx context.Context, streamID, playbackID, internalName, clusterID string) (*commodorepb.ResolveStreamContextResponse, error)
}

// LivePresence is the minimal StreamStateManager surface the registry uses
// to fill StreamEntry.IsLiveNow + SourceNodes on read. Implemented by
// state.StreamStateManager via an adapter wired at startup; tests pass
// nil to skip the read-through.
type LivePresence interface {
	LiveSourceNodes(internalName string) (nodes []string, live bool)
}

// StreamRegistry is the authoritative source-runtime resolver inside
// Foghorn. Every site that needs a Mist source stream name (clip, DVR,
// federation DTSC construction, STREAM_SOURCE bare branch, thumbnail
// keying) must go through this registry. Misses fail closed.
// LocalLocationKey is the key this registry files its own location under. It is
// this Foghorn's CLUSTER_ID, while a federated location from another cell is
// filed under that cell's control cell id, so the Locations map holds two
// namespaces by construction and neither is a media cluster. Callers scanning
// for peers must skip this key, and must not compare any key against a cluster
// id — see the two-key skip the placement readers use for the same map.
func (r *StreamRegistry) LocalLocationKey() string {
	if r == nil {
		return ""
	}
	return r.clusterID
}

type StreamRegistry struct {
	client    streamRegistryCommodore
	clusterID string
	ttl       time.Duration
	// staleMax bounds stale-on-transient-error serving: an expired entry may
	// still be served while age <= ttl+staleMax, but only when re-hydration
	// failed transiently (never on authoritative not-found). Matches the
	// Location sweeper's 5m maxAge by default — peer-fed Locations older than
	// that are evicted anyway.
	staleMax time.Duration

	mu      sync.RWMutex
	byID    map[string]*cachedEntry // keyed by StreamID
	byInt   map[string]*cachedEntry // keyed by InternalName
	byPlay  map[string]*cachedEntry // keyed by PlaybackID
	missLog func(ctx context.Context, refKind, key string)
	// resolveObserver reports resolve outcomes (metrics + stale-serve
	// logging). entity is {source, artifact}; outcome is {cache_hit, hydrated,
	// stale_served, miss, unavailable, error}; key is the lookup reference
	// (log context only, not a metric label).
	resolveObserver func(entity, outcome, key string)

	// hydrateGroup deduplicates concurrent Commodore hydrations for the same
	// reference. During an outage, expired-entry lookups would otherwise
	// each pay the full RPC timeout before stale-serving.
	hydrateGroup singleflight.Group

	// live is consulted on every Resolve to populate IsLiveNow +
	// SourceNodes from the existing StreamStateManager. Nil-safe: when
	// unset, the fields stay zero (registry caches still answer routing
	// questions; live presence is just unknown).
	live LivePresence

	// artifacts holds the artifact half of the inventory (VOD, DVR, Clip,
	// in-flight Processing). Kept as a sibling store so artifact_hash and
	// stream_id can both be UUIDs without map-key collisions.
	artifacts *artifactStore

	// managed holds the reconciler-side bookkeeping for managed
	// (mist-native) streams: per-(cluster, node, stream) Apply snapshots
	// plus the sidecar's heartbeat-reported applied set.
	managed *managedState

	// redisStore + instanceID + redisCancel + redisWg + redisLogger are
	// populated by EnableRedisSync. Mirrors the state.StreamStateManager
	// fields so the persistence story stays consistent across Foghorn
	// caches.
	redisStore  *RedisRegistryStore
	instanceID  string
	redisCancel context.CancelFunc
	redisWg     sync.WaitGroup
	redisLogger logging.Logger

	// sourceLocationLocks serialize this replica's per-stream Location writes.
	// Each write is an optimistic compare-and-set with bounded retries;
	// concurrent advertisements from several peers for one stream would
	// otherwise keep invalidating each other's compare until one exhausts its
	// retries and drops a live peer's Location.
	sourceLocationLocks     [64]*semaphore.Weighted
	sourceLocationLocksOnce sync.Once

	// watermarks tracks per-key changelog positions so stale or replayed
	// peer entries never roll back a later local write. See
	// pkgredis.Watermarks.
	watermarks *pkgredis.Watermarks

	// sourceObservers are told the internal name of every source entry that
	// changed, through this replica's own settled write or a peer replica's
	// changelog entry.
	sourceObservers sourceChangeObservers
}

type cachedEntry struct {
	entry  StreamEntry
	cached time.Time
	// pendingSourceDelete marks an entry whose locations are all gone but whose durable revisioned
	// delete has not yet been published (the tombstone publish failed transiently). The entry is
	// RETAINED so the sweeper retries the durable delete — evicting it locally first would leave
	// nothing to retry from, silently leaking the durable value until it resurrects on a rehydrate.
	// pendingRemovals preserves the Location removals the retry must publish (see
	// SourceLocationWrite.Remove); the store deletes the source only if they leave it empty.
	//
	// BOUNDED RESIDUAL: the marker is process-local. A restart (or retention-gap rehydration) that
	// interrupts a pending delete loses the marker — the surviving durable value rehydrates as a
	// normal entry with its persisted UpdatedAt, and the sweeper re-evicts and re-attempts the
	// delete once that age passes the sweep cutoff. For a sweep-originated eviction the locations
	// were already past maxAge, so the retry lands on the next sweep pass; for a federated-withdraw
	// eviction the peer refreshed UpdatedAt just before withdrawing, so the rehydrated entry can
	// survive up to the full sweep maxAge PLUS one sweep interval before the retry fires. Either
	// way the exposure is bounded staleness of a routing cache entry, not a permanent leak.
	pendingSourceDelete bool
	pendingRemovals     map[string]time.Time
}

// NewStreamRegistry creates a registry backed by the supplied Commodore
// client. ttl bounds how long resolutions are cached. If client is nil,
// every Resolve returns ErrUnknownStream — useful for tests that exercise
// the fail-closed path.
func NewStreamRegistry(client streamRegistryCommodore, clusterID string, ttl time.Duration) *StreamRegistry {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return &StreamRegistry{
		client:     client,
		clusterID:  clusterID,
		ttl:        ttl,
		staleMax:   5 * time.Minute,
		byID:       make(map[string]*cachedEntry),
		byInt:      make(map[string]*cachedEntry),
		byPlay:     make(map[string]*cachedEntry),
		artifacts:  newArtifactStore(),
		managed:    newManagedState(),
		watermarks: pkgredis.NewWatermarks(),
	}
}

// SetStaleMax overrides the stale-serving window (0 disables stale serving).
func (r *StreamRegistry) SetStaleMax(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d >= 0 {
		r.staleMax = d
	}
}

// SetResolveObserver registers a callback invoked with the outcome of every
// source/artifact resolve. Wired in main.go to a counter plus rate-limited
// stale-serve logging.
func (r *StreamRegistry) SetResolveObserver(fn func(entity, outcome, key string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolveObserver = fn
}

func (r *StreamRegistry) observeResolve(entity, outcome, key string) {
	r.mu.RLock()
	fn := r.resolveObserver
	r.mu.RUnlock()
	if fn != nil {
		fn(entity, outcome, key)
	}
}

// SetMissLogger registers a callback the registry invokes on every cache
// miss + Commodore miss. Used by the diagnostics layer to emit
// stream_registry.miss with parsed kind + raw input.
func (r *StreamRegistry) SetMissLogger(fn func(ctx context.Context, refKind, key string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.missLog = fn
}

// SetCommodoreClient swaps the Commodore client. Called from the
// foghorn-side Commodore reconnect path so a registry constructed with
// a nil client at startup (Commodore unreachable) starts resolving
// once Commodore comes back.
func (r *StreamRegistry) SetCommodoreClient(client streamRegistryCommodore) {
	r.mu.Lock()
	r.client = client
	r.mu.Unlock()
}

// SetLivePresence wires the read-through to StreamStateManager. Call at
// startup once the state manager is constructed. Nil unsets.
func (r *StreamRegistry) SetLivePresence(p LivePresence) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.live = p
}

// ClearReplicating unmarks an in-flight replication when the upstream
// pull terminates or expires.
func (r *StreamRegistry) ClearReplicating(internalName string) {
	_ = r.clearReplicating(internalName, "", time.Time{})
}

// ClearReplicatingForNode unmarks the node's pull when the node reported the
// stream absent after having been seen carrying it at presentAt. The copy
// that went away is the pull only when no arrangement, renewal or hand-out
// can have followed presentAt: a viewer handed the pull since then has not
// asked the destination for its source yet, and its STREAM_SOURCE restarts
// the pull from this record. RefreshInboundPullReuse leaves the record
// unchanged for hand-outs within half the start grace of the pull's latest
// start, so only a listing at least that far past the latest start rules
// them out. A pull that is spared is cleared once its start grace runs out
// unlisted. A zero presentAt clears nothing.
func (r *StreamRegistry) ClearReplicatingForNode(internalName, nodeID string, presentAt time.Time) bool {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" || presentAt.IsZero() {
		return false
	}
	return r.clearReplicating(internalName, nodeID, presentAt)
}

// clearReplicating clears active pulls, scoped to nodeID when set. With a
// non-zero presentAt it clears only pulls ClearReplicatingForNode may clear,
// rechecked against the current record so a concurrent hand-out on another
// replica keeps the pull.
func (r *StreamRegistry) clearReplicating(internalName, nodeID string, presentAt time.Time) bool {
	internalName = sourceInternalKey(internalName)
	if internalName == "" {
		return false
	}
	r.mu.RLock()
	ce := r.byInt[internalName]
	var pulls []InboundPull
	if ce != nil {
		pulls = activeInboundPulls(ce.entry.Locations[r.clusterID])
	}
	r.mu.RUnlock()
	stopped := func(pull InboundPull) bool {
		return presentAt.IsZero() || !presentAt.Before(inboundPullStartedAt(pull).Add(inboundPullStartGrace/2))
	}
	changed := false
	for _, pull := range pulls {
		if nodeID != "" && pull.DestNodeID != nodeID {
			continue
		}
		if !stopped(pull) {
			continue
		}
		cleared, err := r.clearInboundPullIf(context.Background(), internalName, pull.DestNodeID, pull.AttemptID, stopped)
		if err != nil && !errors.Is(err, ErrReplicationConflict) && r.redisLogger != nil {
			r.redisLogger.WithError(err).WithField("internal_name", internalName).Warn("Failed to clear inbound pull")
		}
		changed = changed || cleared
	}
	return changed
}

// LocalReplication returns a representative active pull for existence checks.
// Exact-destination routing uses LocalReplicationForNode. Returned state is detached.
func (r *StreamRegistry) LocalReplication(_ context.Context, internalName string) (Location, bool) {
	internalName = sourceInternalKey(internalName)
	if internalName == "" {
		return Location{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	ce, ok := r.byInt[internalName]
	if !ok {
		return Location{}, false
	}
	loc := ce.entry.Locations[r.clusterID]
	pulls := activeInboundPulls(loc)
	if len(pulls) == 0 {
		return Location{}, false
	}
	return replicationView(loc, pulls[0]), true
}

func sourceInternalKey(name string) string {
	name = strings.TrimSpace(name)
	if binding, ok := streamident.ParseRuntimeBinding(name); ok {
		return binding.InternalName
	}
	for _, prefix := range []string{"live+", "pull+"} {
		if strings.HasPrefix(name, prefix) {
			return strings.TrimPrefix(name, prefix)
		}
	}
	return name
}

// AllLocalReplications returns every stream this cluster is currently
// pulling from a peer, keyed by source-stream internal_name.
func (r *StreamRegistry) AllLocalReplications() map[string][]Location {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string][]Location)
	for internalName, ce := range r.byInt {
		loc := ce.entry.Locations[r.clusterID]
		for _, pull := range activeInboundPulls(loc) {
			out[internalName] = append(out[internalName], replicationView(loc, pull))
		}
	}
	return out
}

// SweepStaleLocations removes Locations whose UpdatedAt is older than
// maxAge. Returns the number of Locations dropped + entries deleted
// (when an entry's last Location ages out).
//
// Run by an internal ticker started in StartSweeper; also safe to invoke
// from tests with a small maxAge to force expiry deterministically.
func (r *StreamRegistry) SweepStaleLocations(maxAge time.Duration) (locationsRemoved, entriesEvicted int) {
	if maxAge <= 0 {
		return 0, 0
	}
	cutoff := time.Now().Add(-maxAge)
	type locationRemoval struct {
		internalName string
		identity     StreamEntry
		removals     map[string]time.Time
	}
	var publishRemovals, publishDeletes []locationRemoval
	type expiredOutbound struct {
		internalName string
		pull         OutboundPull
	}
	var expiredPulls []expiredOutbound

	r.mu.Lock()
	for internalName, ce := range r.byInt {
		if ce.pendingSourceDelete {
			if len(ce.entry.Locations) != 0 {
				// A projection landed while the durable delete was pending — the entry is live again;
				// the delete decision is obsolete (the new projection's higher revision owns the key).
				ce.pendingSourceDelete = false
				ce.pendingRemovals = nil
			} else {
				// Retry the durable removal a previous pass could not publish.
				identity := ce.entry
				identity.Locations = nil
				publishDeletes = append(publishDeletes, locationRemoval{internalName: internalName, identity: identity, removals: ce.pendingRemovals})
				continue
			}
		}
		if len(ce.entry.Locations) == 0 {
			continue
		}
		// Each removal carries the expired Location's UpdatedAt, so a renewal another replica
		// committed meanwhile survives the durable removal.
		removed := make(map[string]time.Time)
		for cid, loc := range ce.entry.Locations {
			// Expiry is enacted outside the memory lock against the current
			// durable attempt, so a concurrent peer renewal cannot be erased.
			if cid == r.clusterID {
				for _, pull := range loc.OutboundPullers {
					seen := outboundSeenAt(pull)
					if !seen.IsZero() && !seen.After(cutoff) && len(expiredPulls) < 128 {
						expiredPulls = append(expiredPulls, expiredOutbound{internalName: internalName, pull: pull})
					}
				}
			}
			// UpdatedAt is zero for entries that were hydrated but have
			// never had a Location-level update; treat zero as "fresh".
			if loc.UpdatedAt.IsZero() {
				continue
			}
			// Locations carrying live HA / runtime state are never evictable
			// regardless of UpdatedAt staleness. A stable long-running
			// publisher only touches UpdatedAt at admission time, so the
			// sweeper would otherwise erase SourceActive / OwnerNodeID and
			// reopen duplicate-ingest decisions. The clearing edges for
			// these fields are explicit events (PUSH_INPUT_CLOSE,
			// ClearReplicating, ClearOutboundPull), not time-based.
			if loc.SourceActive ||
				strings.TrimSpace(loc.OwnerNodeID) != "" ||
				strings.TrimSpace(loc.ReplicatingFrom) != "" ||
				len(loc.InboundPulls) > 0 ||
				loc.OutboundRevision > 0 ||
				len(loc.OutboundPullers) > 0 {
				continue
			}
			if loc.UpdatedAt.Before(cutoff) {
				delete(ce.entry.Locations, cid)
				removed[cid] = loc.UpdatedAt
				locationsRemoved++
			}
		}
		if len(removed) == 0 {
			continue
		}
		identity := ce.entry
		identity.Locations = nil
		if len(ce.entry.Locations) == 0 {
			// Do NOT evict the entry yet: publish the durable removal FIRST, and only remove the
			// local entry once it is durably published (below). Evicting first would leave a failed
			// publish with nothing to retry from.
			ce.pendingSourceDelete = true
			ce.pendingRemovals = removed
			publishDeletes = append(publishDeletes, locationRemoval{internalName: internalName, identity: identity, removals: removed})
		} else {
			ce.cached = time.Now()
			publishRemovals = append(publishRemovals, locationRemoval{internalName: internalName, identity: identity, removals: removed})
		}
	}
	r.mu.Unlock()

	expiryCtx, cancelExpiry := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelExpiry()
	for _, expired := range expiredPulls {
		if expiryCtx.Err() != nil {
			break
		}
		pull := expired.pull
		err := r.ClearOutboundPull(expiryCtx, expired.internalName, pull.DestClusterID, pull.DestNodeID, pull.AttemptID, cutoff)
		if err != nil && !errors.Is(err, ErrReplicationConflict) && r.redisLogger != nil {
			r.redisLogger.WithError(err).Warn("Failed to expire outbound pull")
		}
	}
	for _, rm := range publishRemovals {
		r.publishSourceRemovals(rm.identity, rm.removals)
	}
	for _, del := range publishDeletes {
		if !r.publishSourceRemovals(del.identity, del.removals) {
			// Transient failure — the entry stays marked pendingSourceDelete and the next sweep
			// retries the durable removal.
			continue
		}
		// Removal durably published (or obsoleted by a newer write, which owns the key now either
		// way) — evict the local entry, unless a projection re-populated it meanwhile.
		r.mu.Lock()
		if ce, ok := r.byInt[del.internalName]; ok && ce.pendingSourceDelete && len(ce.entry.Locations) == 0 {
			delete(r.byInt, del.internalName)
			if ce.entry.StreamID != "" {
				delete(r.byID, ce.entry.StreamID)
			}
			if ce.entry.PlaybackID != "" {
				delete(r.byPlay, ce.entry.PlaybackID)
			}
			entriesEvicted++
		}
		r.mu.Unlock()
	}
	return locationsRemoved, entriesEvicted
}

// StartSweeper launches a goroutine that periodically calls
// SweepStaleLocations(maxAge) every interval. Cancel via ctx. Returns
// immediately; the sweeper runs until ctx is done. Default tuning is
// 30s tick / 5m maxAge.
func (r *StreamRegistry) StartSweeper(ctx context.Context, interval, maxAge time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if maxAge <= 0 {
		maxAge = 5 * time.Minute
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				r.SweepStaleLocations(maxAge)
			}
		}
	}()
}

// CachedSourceByInternalName returns a locally known source without issuing a
// control-plane request. Blocking Mist triggers use it after materialization
// has installed the source identity in this registry.
func (r *StreamRegistry) CachedSourceByInternalName(internalName string) (StreamEntry, bool) {
	entry, fresh, stale := r.lookupEntry(r.byInt, strings.TrimSpace(internalName))
	return entry, fresh || stale
}

// ResolveSourceByInternalName resolves a concrete Mist source internal_name
// to its canonical StreamEntry. Bare names from Mist triggers (STREAM_SOURCE,
// USER_NEW, thumbnails) feed in here.
func (r *StreamRegistry) ResolveSourceByInternalName(ctx context.Context, internalName string) (StreamEntry, error) {
	internalName = strings.TrimSpace(internalName)
	if internalName == "" {
		return StreamEntry{}, ErrUnknownStream
	}
	// STREAM_SOURCE / thumbnail callers need routing only, not the auth bit.
	return r.resolveSource(ctx, r.byInt, internalName, "internal_name", "", "", internalName, false)
}

// ResolveSourceByPlaybackID resolves a public playback ID to the canonical
// StreamEntry. Used by playback/PLAY_REWRITE paths that already have the
// public ID and need to discover the routing target. requireAuth=true so a
// routing-only warm entry (from PUSH_REWRITE admission) is hydrated to fill the
// RequiresAuth/ClusterPeers identity the live resolve depends on.
func (r *StreamRegistry) ResolveSourceByPlaybackID(ctx context.Context, playbackID string) (StreamEntry, error) {
	playbackID = strings.TrimSpace(playbackID)
	if playbackID == "" {
		return StreamEntry{}, ErrUnknownStream
	}
	return r.resolveSource(ctx, r.byPlay, playbackID, "playback_id", "", playbackID, "", true)
}

// ResolveSourceByStreamID resolves a Commodore stream_id UUID. Used by API
// flows (clip dispatch, DVR start) that already hold the stream UUID.
func (r *StreamRegistry) ResolveSourceByStreamID(ctx context.Context, streamID string) (StreamEntry, error) {
	streamID = strings.TrimSpace(streamID)
	if streamID == "" {
		return StreamEntry{}, ErrUnknownStream
	}
	// Clip/DVR dispatch needs routing only, not the auth bit.
	return r.resolveSource(ctx, r.byID, streamID, "stream_id", streamID, "", "", false)
}

// resolveSource is the shared lookup -> hydrate -> stale-fallback chain behind the
// three ResolveSourceBy* entry points:
//
//	fresh cache hit          -> serve
//	hydrate succeeds         -> serve (the 30s TTL is the revalidation cadence)
//	authoritative not-found  -> fail (flows to identity's negative cache)
//	transient hydrate error  -> serve the expired entry while within staleMax
//	otherwise                -> return the transient error
//
// Stale entries are good enough for routing because runtime Locations are
// maintained by live paths (admission, federation ads, redis sync) that touch
// ce.cached independently of Commodore; only identity refresh stalls during
// an outage.
func (r *StreamRegistry) resolveSource(ctx context.Context, m map[string]*cachedEntry, key, refKind, streamID, playbackID, internalName string, requireAuth bool) (StreamEntry, error) {
	entry, fresh, stale := r.lookupEntry(m, key)
	// A fresh entry short-circuits hydrate — UNLESS the caller needs the auth
	// identity (live PLAY_REWRITE resolve) and this entry was populated by a
	// routing-only path (PUSH_REWRITE admission / managed-stream upsert) that
	// never set RequiresAuthKnown. Then fall through to hydrate to fill it.
	// Once hydrated, store() merges RequiresAuthKnown onto the same entry so
	// subsequent resolves are fast again — this self-heals regardless of which
	// upsert path created the entry.
	if fresh && (!requireAuth || entry.RequiresAuthKnown) {
		r.observeResolve("source", "cache_hit", key)
		return entry, nil
	}
	hydrated, err := r.hydrate(ctx, refKind, streamID, playbackID, internalName)
	if err == nil {
		r.observeResolve("source", "hydrated", key)
		// The refresh carries identity only. The entry it was merged into also
		// has the publisher and pulls of each cell, which callers route by.
		if merged, ok := r.lookup(m, key); ok {
			return merged, nil
		}
		return hydrated, nil
	}
	if errors.Is(err, ErrUnknownStream) {
		// Authoritative "doesn't exist": never serve stale over it.
		r.observeResolve("source", "miss", key)
		return StreamEntry{}, err
	}
	// Transient hydrate failure: serve the best cached entry we have — a stale
	// entry, or the fresh routing-only entry we declined above. The latter
	// keeps RequiresAuthKnown=false, so an auth consumer fails closed on it
	// rather than treating "unknown" as "public".
	if stale || fresh {
		r.observeResolve("source", "stale_served", key)
		return entry, nil
	}
	if errors.Is(err, ErrRegistryUnavailable) {
		r.observeResolve("source", "unavailable", key)
	} else {
		r.observeResolve("source", "error", key)
	}
	return StreamEntry{}, err
}

// lookupEntry reads a cached entry and classifies its age: fresh (within
// ttl), stale (expired but within ttl+staleMax; servable only as a fallback
// when re-hydration fails transiently), or neither (zero entry returned).
func (r *StreamRegistry) lookupEntry(m map[string]*cachedEntry, key string) (StreamEntry, bool, bool) {
	// All reads of *cachedEntry must happen under the lock; writers
	// (ProjectSource, UpsertLocalSource, UpsertFederatedSource, sweeper)
	// mutate ce.entry struct fields and ce.cached in place. Deep-copy
	// the Locations map here too so the live-presence enrichment below
	// runs against a private copy and doesn't race with future writes.
	r.mu.RLock()
	ce, ok := m[key]
	if !ok {
		r.mu.RUnlock()
		return StreamEntry{}, false, false
	}
	age := time.Since(ce.cached)
	fresh := age <= r.ttl
	stale := !fresh && age <= r.ttl+r.staleMax
	if !fresh && !stale {
		r.mu.RUnlock()
		return StreamEntry{}, false, false
	}
	entry := ce.entry
	entry.Locations = cloneLocations(entry.Locations)
	live := r.live
	r.mu.RUnlock()

	// Live presence is read-through on every lookup so callers always see
	// fresh state without the registry having to subscribe to every Mist
	// trigger. StreamStateManager remains the source of truth for the
	// local Location; peer Locations carry IsLiveNow from the most recent
	// StreamAdvertisement (the peer cluster's observation).
	if live != nil && entry.InternalName != "" {
		nodes, isLive := live.LiveSourceNodes(entry.InternalName)
		local := entry.Locations[r.clusterID]
		local.ClusterID = r.clusterID
		local.IsLiveNow = isLive
		local.SourceNodes = nodes
		local.UpdatedAt = time.Now()
		if entry.Locations == nil {
			entry.Locations = make(map[string]Location)
		}
		entry.Locations[r.clusterID] = local
	}
	return entry, fresh, stale
}

// lookup is the fresh-only view of lookupEntry, for callers (and tests) that
// must never see a stale entry.
func (r *StreamRegistry) lookup(m map[string]*cachedEntry, key string) (StreamEntry, bool) {
	e, fresh, _ := r.lookupEntry(m, key)
	return e, fresh
}

// hydrateTimeout caps a detached hydrate round; comfortably above a healthy
// Commodore RPC, well below request-queue pain.
const hydrateTimeout = 5 * time.Second

// hydrate resolves identity from Commodore, deduplicating concurrent calls
// for the same reference through a singleflight group. The RPC runs on a
// context detached from the first caller's cancellation (values preserved,
// own timeout): waiters share the result, so an abandoned caller must not
// fail the whole round into a transient error for everyone.
func (r *StreamRegistry) hydrate(ctx context.Context, refKind, streamID, playbackID, internalName string) (StreamEntry, error) {
	key := refKind + "|" + firstNonEmpty(streamID, playbackID, internalName)
	v, err := awaitShared(ctx, r.hydrateGroup.DoChan(key, func() (any, error) {
		hCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hydrateTimeout)
		defer cancel()
		return r.hydrateOnce(hCtx, refKind, streamID, playbackID, internalName)
	}))
	if err != nil {
		return StreamEntry{}, err
	}
	entry, ok := v.(StreamEntry)
	if !ok {
		return StreamEntry{}, ErrRegistryUnavailable
	}
	return entry, nil
}

// awaitShared returns a singleflight round's result, or ctx's error once this
// caller's time is up. The round itself goes on for its other waiters.
func awaitShared(ctx context.Context, round <-chan singleflight.Result) (any, error) {
	select {
	case result := <-round:
		return result.Val, result.Err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *StreamRegistry) hydrateOnce(ctx context.Context, refKind, streamID, playbackID, internalName string) (StreamEntry, error) {
	// Read client under the lock; SetCommodoreClient can swap it from
	// the reconnect goroutine.
	r.mu.RLock()
	client := r.client
	r.mu.RUnlock()
	if client == nil {
		// Transient: Commodore not connected (boot window / reconnect) is
		// not "stream doesn't exist"; misclassifying it would negative-cache
		// real streams for 30s at the identity layer.
		r.recordMiss(ctx, refKind, firstNonEmpty(streamID, playbackID, internalName))
		return StreamEntry{}, ErrRegistryUnavailable
	}
	// Hydration is an identifier-only read: declare no cluster. This Foghorn's
	// CLUSTER_ID names the process, which serves many virtual media clusters,
	// so declaring it would submit an infrastructure cluster to the entitlement
	// gate and would override the stream's actual placement in the answer.
	resp, err := client.ResolveStreamContext(ctx, streamID, playbackID, internalName, "")
	if err != nil {
		r.recordMiss(ctx, refKind, firstNonEmpty(streamID, playbackID, internalName))
		return StreamEntry{}, fmt.Errorf("stream_registry: commodore lookup: %w", err)
	}
	if resp == nil || !resp.GetAdmitted() {
		r.recordMiss(ctx, refKind, firstNonEmpty(streamID, playbackID, internalName))
		return StreamEntry{}, ErrUnknownStream
	}

	mode, err := IngestModeFromWire(resp.GetIngestMode())
	if err != nil {
		// Commodore returned an admitted row but no usable ingest_mode.
		// This is a Commodore-side bug; fail closed rather than guess.
		r.recordMiss(ctx, refKind, firstNonEmpty(streamID, playbackID, internalName))
		return StreamEntry{}, fmt.Errorf("stream_registry: %w (stream_id=%s): %w",
			ErrUnknownStream, resp.GetStreamId(), err)
	}

	entry := StreamEntry{
		StreamID:          resp.GetStreamId(),
		TenantID:          resp.GetTenantId(),
		PlaybackID:        resp.GetPlaybackId(),
		InternalName:      resp.GetInternalName(),
		IngestMode:        mode,
		RuntimeName:       RuntimeNameFor(mode, resp.GetInternalName()),
		OriginClusterID:   resp.GetOriginClusterId(),
		RequiresAuth:      resp.GetRequiresAuth(),
		RequiresAuthKnown: true,
		ClusterPeers:      resp.GetClusterPeers(),
		HydratedAt:        time.Now(),
	}
	r.store(entry)
	return entry, nil
}

// store persists a hydrated StreamEntry. When an entry already exists
// for the same stream (TTL refresh case), identity fields are merged
// into the existing cachedEntry rather than replacing it — this
// preserves runtime Locations (SourceActive, OwnerNodeID,
// ReplicatingFrom, PullDTSCURL, OutboundPullers) across cache
// refresh. Replacing the entry on every hydrate would silently drop
// duplicate-ingest protection and origin-pull state every TTL window.
func (r *StreamRegistry) store(e StreamEntry) {
	if e.InternalName == "" && e.StreamID == "" && e.PlaybackID == "" {
		return
	}
	var snapshot StreamEntry
	r.mu.Lock()
	// Find any existing cached entry that this hydration corresponds to.
	var ce *cachedEntry
	if e.InternalName != "" {
		ce = r.byInt[e.InternalName]
	}
	if ce == nil && e.StreamID != "" {
		ce = r.byID[e.StreamID]
	}
	if ce == nil && e.PlaybackID != "" {
		ce = r.byPlay[e.PlaybackID]
	}
	if ce == nil {
		ce = &cachedEntry{entry: e, cached: time.Now()}
	} else {
		// Merge identity fields; preserve Locations + HydratedAt.
		if e.StreamID != "" {
			ce.entry.StreamID = e.StreamID
		}
		if e.TenantID != "" {
			ce.entry.TenantID = e.TenantID
		}
		if e.PlaybackID != "" {
			ce.entry.PlaybackID = e.PlaybackID
		}
		if e.InternalName != "" {
			ce.entry.InternalName = e.InternalName
		}
		if e.IngestMode != 0 {
			ce.entry.IngestMode = e.IngestMode
			ce.entry.RuntimeName = e.RuntimeName
		}
		if e.OriginClusterID != "" {
			ce.entry.OriginClusterID = e.OriginClusterID
		}
		// Auth/peers are only meaningful from an authoritative hydrate
		// (RequiresAuthKnown). Guarding on it means a non-authoritative
		// store (should one ever reach here) can't blank a known auth bit,
		// while a real refresh still updates peers — including to empty.
		if e.RequiresAuthKnown {
			ce.entry.RequiresAuth = e.RequiresAuth
			ce.entry.RequiresAuthKnown = true
			ce.entry.ClusterPeers = e.ClusterPeers
		}
		ce.cached = time.Now()
	}
	if ce.entry.StreamID != "" {
		r.byID[ce.entry.StreamID] = ce
	}
	if ce.entry.InternalName != "" {
		r.byInt[ce.entry.InternalName] = ce
	}
	if ce.entry.PlaybackID != "" {
		r.byPlay[ce.entry.PlaybackID] = ce
	}
	snapshot = ce.entry
	// Hydration refreshes identity only; the cached Locations may be stale for
	// their writers, and publishing them would roll back or erase newer ones.
	snapshot.Locations = nil
	r.mu.Unlock()
	r.publishUpsertSource(snapshot)
}

// Snapshot returns a copy of every currently-cached entry, used by the
// /debug/stream-registry diagnostics endpoint.
func (r *StreamRegistry) Snapshot() []StreamEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	seen := make(map[string]struct{}, len(r.byInt)+len(r.byID))
	out := make([]StreamEntry, 0, len(r.byInt)+len(r.byID))
	appendEntry := func(ce *cachedEntry) {
		if ce == nil {
			return
		}
		key := ce.entry.StreamID
		if key == "" {
			key = ce.entry.InternalName
		}
		if key == "" {
			return
		}
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		entry := ce.entry
		entry.Locations = cloneLocations(entry.Locations)
		out = append(out, entry)
	}
	for _, ce := range r.byID {
		appendEntry(ce)
	}
	for _, ce := range r.byInt {
		appendEntry(ce)
	}
	return out
}

func (r *StreamRegistry) recordMiss(ctx context.Context, refKind, key string) {
	r.mu.RLock()
	fn := r.missLog
	r.mu.RUnlock()
	if fn != nil {
		fn(ctx, refKind, key)
	}
}

func firstNonEmpty(a, b, c string) string {
	if a != "" {
		return a
	}
	if b != "" {
		return b
	}
	return c
}
