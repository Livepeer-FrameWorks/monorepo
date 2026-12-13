package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	goredis "github.com/redis/go-redis/v9"
)

// RemoteEdgeCache stores cross-cluster state in Redis for federation scoring.
// All keys use the {cluster_id}: hash-tag prefix so they slot together with
// the local state store (same pattern as state.RedisStateStore).
type RemoteEdgeCache struct {
	client    goredis.UniversalClient
	clusterID string
	logger    logging.Logger
}

// NewRemoteEdgeCache creates a cache backed by the given Redis client.
func NewRemoteEdgeCache(client goredis.UniversalClient, clusterID string, logger logging.Logger) *RemoteEdgeCache {
	return &RemoteEdgeCache{
		client:    client,
		clusterID: clusterID,
		logger:    logger,
	}
}

// TTLs for remote state. Short TTLs ensure stale data expires quickly when
// a PeerChannel drops or a replication ends.
const (
	remoteReplicationTTL  = 5 * time.Minute
	originPullLockTTL     = 15 * time.Second
	leaderLeaseTTL        = 15 * time.Second
	peerAddrTTL           = 30 * time.Second
	remoteLiveStreamTTL   = 30 * time.Second // refreshed by the periodic live-lifecycle re-broadcast
	remoteOfflineFenceTTL = time.Hour
)

// TryAcquireLeaderLease attempts to acquire a leader lease for the given role.
// Returns true if this instance is now the leader. Uses SET NX with TTL.
func (c *RemoteEdgeCache) TryAcquireLeaderLease(ctx context.Context, role, instanceID string) bool {
	key := fmt.Sprintf("{%s}:leader:%s", c.clusterID, role)
	ok, err := c.client.SetNX(ctx, key, instanceID, leaderLeaseTTL).Result()
	if err != nil {
		return false
	}
	if ok {
		return true
	}
	// Check if we already hold the lease (re-entrant)
	val, err := c.client.Get(ctx, key).Result()
	return err == nil && val == instanceID
}

// Lua scripts keep lease ownership verification and mutation atomic.
var renewLeaseScript = goredis.NewScript(`
if redis.call('get', KEYS[1]) == ARGV[1] then
  return redis.call('pexpire', KEYS[1], ARGV[2])
else
  return 0
end
`)

var releaseLeaseScript = goredis.NewScript(`
if redis.call('get', KEYS[1]) == ARGV[1] then
  return redis.call('del', KEYS[1])
else
  return 0
end
`)

// GetLeaderInstance returns the instance currently holding the role's leader lease ("" when none).
func (c *RemoteEdgeCache) GetLeaderInstance(ctx context.Context, role string) string {
	key := fmt.Sprintf("{%s}:leader:%s", c.clusterID, role)
	v, err := c.client.Get(ctx, key).Result()
	if err != nil {
		return ""
	}
	return v
}

// leaderProgressTTL keeps a role's last progress record long after its
// leader is gone, so the record still tells when the role last progressed.
const leaderProgressTTL = 24 * time.Hour

// RecordLeaderProgress records that instanceID, holding role's lease,
// finished a round of the role's work now.
func (c *RemoteEdgeCache) RecordLeaderProgress(ctx context.Context, role, instanceID string) error {
	value := instanceID + " " + strconv.FormatInt(time.Now().UnixMilli(), 10)
	return c.client.Set(ctx, c.keyLeaderProgress(role), value, leaderProgressTTL).Err()
}

// LeaderRecord is what the cell's Redis holds about a role's leader.
type LeaderRecord struct {
	// Holder holds the lease now; empty when nobody does.
	Holder string
	// Renewed is when Holder last renewed the lease, from the lease's
	// remaining TTL; zero when nobody holds it.
	Renewed time.Time
	// ProgressHolder is the leader that last recorded progress, at Progress;
	// both are empty when none did within leaderProgressTTL.
	ProgressHolder string
	Progress       time.Time
}

// ReadLeaderRecord reads role's lease and its last progress record.
func (c *RemoteEdgeCache) ReadLeaderRecord(ctx context.Context, role string) (LeaderRecord, error) {
	leaseKey := fmt.Sprintf("{%s}:leader:%s", c.clusterID, role)
	pipe := c.client.Pipeline()
	holderCmd := pipe.Get(ctx, leaseKey)
	ttlCmd := pipe.PTTL(ctx, leaseKey)
	progressCmd := pipe.Get(ctx, c.keyLeaderProgress(role))
	readAt := time.Now()
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, goredis.Nil) {
		return LeaderRecord{}, err
	}
	var rec LeaderRecord
	if holder, err := holderCmd.Result(); err == nil {
		rec.Holder = holder
		if ttl, ttlErr := ttlCmd.Result(); ttlErr == nil && ttl > 0 {
			rec.Renewed = readAt.Add(ttl - leaderLeaseTTL)
		}
	}
	if raw, err := progressCmd.Result(); err == nil {
		holder, at, ok := strings.Cut(raw, " ")
		if ms, parseErr := strconv.ParseInt(at, 10, 64); ok && parseErr == nil {
			rec.ProgressHolder = holder
			rec.Progress = time.UnixMilli(ms)
		}
	}
	return rec, nil
}

// RenewLeaderLease atomically extends the TTL if we still hold the lease.
func (c *RemoteEdgeCache) RenewLeaderLease(ctx context.Context, role, instanceID string) bool {
	key := fmt.Sprintf("{%s}:leader:%s", c.clusterID, role)
	ttlMs := int64(leaderLeaseTTL / time.Millisecond)
	result, err := renewLeaseScript.Run(ctx, c.client, []string{key}, instanceID, ttlMs).Int64()
	return err == nil && result == 1
}

// ReleaseLeaderLease atomically releases the lease if we hold it.
func (c *RemoteEdgeCache) ReleaseLeaderLease(ctx context.Context, role, instanceID string) {
	key := fmt.Sprintf("{%s}:leader:%s", c.clusterID, role)
	releaseLeaseScript.Run(ctx, c.client, []string{key}, instanceID) //nolint:errcheck
}

// --- Key helpers ---

func (c *RemoteEdgeCache) keyLeaderProgress(role string) string {
	return fmt.Sprintf("{%s}:leader_progress:%s", c.clusterID, role)
}

func (c *RemoteEdgeCache) keyRemoteReplication(streamName, peerClusterID string) string {
	return fmt.Sprintf("{%s}:remote_replications:%s:%s", c.clusterID, streamName, peerClusterID)
}

func (c *RemoteEdgeCache) keyRemoteReplicationPattern(streamName string) string {
	return fmt.Sprintf("{%s}:remote_replications:%s:*", c.clusterID, streamName)
}

func (c *RemoteEdgeCache) keyOriginPullLock(streamName string) string {
	return fmt.Sprintf("{%s}:origin_pull_lock:%s", c.clusterID, streamName)
}

func (c *RemoteEdgeCache) keyPeerHintContribution(contributorID string) string {
	return fmt.Sprintf("{%s}:peer_hints:v2:%s", c.clusterID, contributorID)
}

func (c *RemoteEdgeCache) keyPeerHintContributionPattern() string {
	return fmt.Sprintf("{%s}:peer_hints:v2:*", c.clusterID)
}

func (c *RemoteEdgeCache) keyPeerConnectivity() string {
	return fmt.Sprintf("{%s}:peer_connectivity:v1", c.clusterID)
}

// peerConnectivityTTL spans three leader advertisement ticks, so one missed
// publish does not flip every peer to unreachable on the other replicas.
const peerConnectivityTTL = 15 * time.Second

// PeerConnectivity is the leader's view of which PeerChannels are up, keyed
// by peer cluster and carrying the address each channel was opened to.
type PeerConnectivity struct {
	LeaderInstanceID string            `json:"leader_instance_id"`
	PublishedAtMilli int64             `json:"published_at_ms"`
	Connected        map[string]string `json:"connected"`
}

// PublishPeerConnectivity replaces the cell's connectivity snapshot. Only the
// PeerManager leader holds PeerChannels, so it is the only writer.
func (c *RemoteEdgeCache) PublishPeerConnectivity(ctx context.Context, snapshot PeerConnectivity) error {
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return fmt.Errorf("marshal peer connectivity: %w", err)
	}
	return c.client.Set(ctx, c.keyPeerConnectivity(), raw, peerConnectivityTTL).Err()
}

// GetPeerConnectivity returns the leader's latest snapshot; ok is false when
// none is live.
func (c *RemoteEdgeCache) GetPeerConnectivity(ctx context.Context) (PeerConnectivity, bool, error) {
	raw, err := c.client.Get(ctx, c.keyPeerConnectivity()).Bytes()
	if errors.Is(err, goredis.Nil) {
		return PeerConnectivity{}, false, nil
	}
	if err != nil {
		return PeerConnectivity{}, false, err
	}
	var snapshot PeerConnectivity
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return PeerConnectivity{}, false, fmt.Errorf("decode peer connectivity: %w", err)
	}
	return snapshot, true, nil
}

func (c *RemoteEdgeCache) keyRemoteLiveStream(tenantID, internalName, originClusterID string) string {
	return fmt.Sprintf("{%s}:remote_live_streams:v3:records:%s:%s:%s", c.clusterID, tenantID, internalName, originClusterID)
}

func (c *RemoteEdgeCache) keyRemoteLiveStreamOrigins(tenantID, internalName string) string {
	return fmt.Sprintf("{%s}:remote_live_streams:v3:origins:%s:%s", c.clusterID, tenantID, internalName)
}

// --- Remote Replication Events (per-stream, per-peer, TTL 5m) ---

// RemoteReplicationEntry records that a peer cluster has a stream available.
type RemoteReplicationEntry struct {
	StreamName string `json:"stream_name"`
	NodeID     string `json:"node_id"`
	ClusterID  string `json:"cluster_id"`
	// ControlCellID is the cell the sending Foghorn advertises itself as. ClusterID
	// above is the PeerChannel identity the frame arrived under — the sender's own
	// cluster. Neither is the media cluster hosting the replica, which the sender
	// reports separately as MediaClusterID.
	ControlCellID string `json:"control_cell_id,omitempty"`
	// MediaClusterID is the media cluster the replica actually lands in, as the
	// sender reported it. Loop prevention needs all three because callers name the
	// remote in different namespaces: the placement and DVR paths name a cell,
	// while the legacy /source path names the origin media cluster from Commodore.
	MediaClusterID string `json:"media_cluster_id,omitempty"`
	BaseURL        string `json:"base_url"`
	DTSCURL        string `json:"dtsc_url"`
	Available      bool   `json:"available"`
	UpdatedAt      int64  `json:"updated_at"`
}

// SetRemoteReplication writes a replication event from a peer.
func (c *RemoteEdgeCache) SetRemoteReplication(ctx context.Context, peerClusterID string, entry *RemoteReplicationEntry) error {
	data, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("marshal remote replication: %w", err)
	}
	key := c.keyRemoteReplication(entry.StreamName, peerClusterID)
	if !entry.Available {
		return c.client.Del(ctx, key).Err()
	}
	return c.client.Set(ctx, key, data, remoteReplicationTTL).Err()
}

// GetRemoteReplications returns all peer clusters replicating a given stream.
func (c *RemoteEdgeCache) GetRemoteReplications(ctx context.Context, streamName string) ([]*RemoteReplicationEntry, error) {
	pattern := c.keyRemoteReplicationPattern(streamName)
	return scanEntriesMode[RemoteReplicationEntry](ctx, c.client, pattern, true)
}

// --- Origin Pull Locking (per-stream, short-lease) ---

// TryAcquireOriginPullLock elects one Foghorn instance to arrange the
// initial origin pull for a stream. The short lease only closes the
// concurrent arrange race; the durable replication mark lives on
// control.StreamRegistry.
func (c *RemoteEdgeCache) TryAcquireOriginPullLock(ctx context.Context, streamName, owner string) bool {
	ok, err := c.AcquireOriginPullLock(ctx, streamName, owner)
	return err == nil && ok
}

// AcquireOriginPullLock distinguishes a contended lease from unavailable state.
// The caller supplies a key containing both stream and exact destination identity.
func (c *RemoteEdgeCache) AcquireOriginPullLock(ctx context.Context, key, owner string) (bool, error) {
	if key == "" || owner == "" {
		return false, fmt.Errorf("origin-pull lease key and owner are required")
	}
	return c.client.SetNX(ctx, c.keyOriginPullLock(key), owner, originPullLockTTL).Result()
}

// ReleaseOriginPullLock releases the origin-pull lock only if this instance
// still owns it.
func (c *RemoteEdgeCache) ReleaseOriginPullLock(ctx context.Context, streamName, owner string) {
	if streamName == "" || owner == "" {
		return
	}
	releaseLeaseScript.Run(ctx, c.client, []string{c.keyOriginPullLock(streamName)}, owner) //nolint:errcheck
}

// --- Versioned peer-hint contributions ---

// PeerHint is the shared federation-discovery record: everything a LEADER needs to establish a
// usable, tenant-authorized peer channel for a peer another replica discovered — address alone is
// not enough (a Redis-created peer with no lifecycle/tenants filters every scoped broadcast).
type PeerHint struct {
	// Addr is the stable address the long-lived peer channel dials.
	Addr string `json:"addr"`
	// Addrs lists every known replica, Addr first. Request/response RPCs fail
	// over across it; the peer channel never moves between its entries.
	Addrs         []string `json:"addrs,omitempty"`
	ControlCellID string   `json:"control_cell_id,omitempty"`
	AlwaysOn      bool     `json:"always_on,omitempty"`
	Tenants       []string `json:"tenants,omitempty"`
}

func normalizePeerHint(h PeerHint) (PeerHint, error) {
	if h.ControlCellID != "" && !validPullIdentity(h.ControlCellID) {
		return PeerHint{}, errors.New("peer hint has invalid control-cell identity")
	}
	h.Addr = strings.TrimSpace(h.Addr)
	if h.Addr == "" {
		return PeerHint{}, errors.New("peer hint has empty address")
	}
	h.Addrs = peerReplicaAddrs(h.Addr, h.Addrs)
	seen := make(map[string]struct{}, len(h.Tenants))
	tenants := make([]string, 0, len(h.Tenants))
	for _, tenantID := range h.Tenants {
		tenantID = strings.TrimSpace(tenantID)
		if tenantID == "" {
			continue
		}
		if _, ok := seen[tenantID]; ok {
			continue
		}
		seen[tenantID] = struct{}{}
		tenants = append(tenants, tenantID)
	}
	slices.Sort(tenants)
	h.Tenants = tenants
	if !h.AlwaysOn && len(h.Tenants) == 0 {
		return PeerHint{}, errors.New("stream-scoped peer hint has no tenant scope")
	}
	return h, nil
}

// peerReplicaAddrs returns primary followed by the other distinct, non-empty
// replicas in their given order.
func peerReplicaAddrs(primary string, replicas []string) []string {
	result := make([]string, 0, len(replicas)+1)
	result = append(result, primary)
	for _, addr := range replicas {
		addr = strings.TrimSpace(addr)
		if addr != "" && !slices.Contains(result, addr) {
			result = append(result, addr)
		}
	}
	return result
}

const peerHintContributionVersion = uint32(2)

type peerHintContribution struct {
	Version              uint32              `json:"version"`
	ContributorID        string              `json:"contributor_id"`
	PublishedAtUnixMilli int64               `json:"published_at_unix_milli"`
	Hints                map[string]PeerHint `json:"hints"`
}

// PublishPeerHints replaces one leased contributor's complete authority snapshot. Empty snapshots
// are meaningful: they revoke that contributor immediately. Each contributor has its own key and
// TTL, so refreshing one writer cannot preserve another writer's stale tenants or peers. Readers
// consume only records from this versioned namespace.
func (c *RemoteEdgeCache) PublishPeerHints(ctx context.Context, contributorID string, hints map[string]PeerHint) error {
	contributorID = strings.TrimSpace(contributorID)
	if contributorID == "" {
		return errors.New("peer hint contribution has empty contributor id")
	}
	normalized := make(map[string]PeerHint, len(hints))
	for clusterID, hint := range hints {
		clusterID = strings.TrimSpace(clusterID)
		if clusterID == "" {
			return errors.New("peer hint has empty cluster id")
		}
		var err error
		hint, err = normalizePeerHint(hint)
		if err != nil {
			return fmt.Errorf("normalize peer hint %s: %w", clusterID, err)
		}
		normalized[clusterID] = hint
	}
	record := peerHintContribution{
		Version:              peerHintContributionVersion,
		ContributorID:        contributorID,
		PublishedAtUnixMilli: time.Now().UnixMilli(),
		Hints:                normalized,
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshal peer hint contribution: %w", err)
	}
	return c.client.Set(ctx, c.keyPeerHintContribution(contributorID), raw, peerAddrTTL).Err()
}

const quartermasterPeerSnapshotVersion = uint32(1)

type quartermasterPeerSnapshot struct {
	Version              uint32              `json:"version"`
	ConfirmedAtUnixMilli int64               `json:"confirmed_at_unix_milli"`
	Hints                map[string]PeerHint `json:"hints"`
}

func (c *RemoteEdgeCache) keyQuartermasterPeerSnapshot() string {
	return fmt.Sprintf("{%s}:peer_quartermaster_snapshot:v1", c.clusterID)
}

// StoreQuartermasterPeerSnapshot records the peer set Quartermaster last
// answered. It has no expiry: Quartermaster is the only writer of the peer
// set, so its last answer stays correct until it answers again, and a leader
// that takes over while Quartermaster is unreachable starts from it. A peer
// the lease contribution would refuse is left out here too.
func (c *RemoteEdgeCache) StoreQuartermasterPeerSnapshot(ctx context.Context, hints map[string]PeerHint, confirmedAt time.Time) error {
	normalized := make(map[string]PeerHint, len(hints))
	for clusterID, hint := range hints {
		clusterID = strings.TrimSpace(clusterID)
		normalizedHint, err := normalizePeerHint(hint)
		if clusterID == "" || err != nil {
			continue
		}
		normalized[clusterID] = normalizedHint
	}
	raw, err := json.Marshal(quartermasterPeerSnapshot{Version: quartermasterPeerSnapshotVersion, ConfirmedAtUnixMilli: confirmedAt.UnixMilli(), Hints: normalized})
	if err != nil {
		return fmt.Errorf("marshal Quartermaster peer snapshot: %w", err)
	}
	return c.client.Set(ctx, c.keyQuartermasterPeerSnapshot(), raw, 0).Err()
}

// LoadQuartermasterPeerSnapshot returns the peer set Quartermaster last
// answered and when. found is false when none was stored or the stored record
// cannot be read; a Redis failure is an error.
func (c *RemoteEdgeCache) LoadQuartermasterPeerSnapshot(ctx context.Context) (hints map[string]PeerHint, confirmedAt time.Time, found bool, err error) {
	raw, err := c.client.Get(ctx, c.keyQuartermasterPeerSnapshot()).Bytes()
	if errors.Is(err, goredis.Nil) {
		return nil, time.Time{}, false, nil
	}
	if err != nil {
		return nil, time.Time{}, false, err
	}
	// A record this release cannot read is treated as absent: the next
	// Quartermaster answer overwrites it.
	record, readable := decodeQuartermasterPeerSnapshot(raw)
	if !readable {
		c.logger.Warn("Ignoring malformed Quartermaster peer snapshot")
		return nil, time.Time{}, false, nil
	}
	hints = make(map[string]PeerHint, len(record.Hints))
	for clusterID, hint := range record.Hints {
		normalizedHint, normalizeErr := normalizePeerHint(hint)
		if strings.TrimSpace(clusterID) == "" || normalizeErr != nil {
			c.logger.WithField("peer_cluster", clusterID).Warn("Ignoring invalid peer in Quartermaster peer snapshot")
			continue
		}
		hints[strings.TrimSpace(clusterID)] = normalizedHint
	}
	return hints, time.UnixMilli(record.ConfirmedAtUnixMilli), true, nil
}

func decodeQuartermasterPeerSnapshot(raw []byte) (quartermasterPeerSnapshot, bool) {
	var record quartermasterPeerSnapshot
	if err := json.Unmarshal(raw, &record); err != nil {
		return quartermasterPeerSnapshot{}, false
	}
	return record, record.Version == quartermasterPeerSnapshotVersion
}

type selectedPeerHint struct {
	hint          PeerHint
	contributorID string
	publishedAt   int64
	unrestricted  bool
}

// GetPeerAddresses aggregates only live v2 contributions. Tenant scope is the union of CURRENT
// leases, while lifecycle/address authority is selected deterministically from the strongest,
// newest contribution. Expired or replaced contributions therefore revoke authority. An invalid
// contribution is omitted independently, leaving other valid contributions usable.
func (c *RemoteEdgeCache) GetPeerAddresses(ctx context.Context) (map[string]PeerHint, error) {
	keys, err := c.scanKeys(ctx, c.keyPeerHintContributionPattern())
	if err != nil {
		return nil, err
	}
	selected := make(map[string]selectedPeerHint)
	for _, key := range keys {
		raw, getErr := c.client.Get(ctx, key).Bytes()
		if errors.Is(getErr, goredis.Nil) {
			continue
		}
		if getErr != nil {
			return nil, getErr
		}
		var record peerHintContribution
		if decodeErr := json.Unmarshal(raw, &record); decodeErr != nil || record.Version != peerHintContributionVersion || strings.TrimSpace(record.ContributorID) == "" {
			c.logger.WithField("key", key).Warn("Ignoring malformed v2 peer-hint contribution")
			continue
		}
		for clusterID, rawHint := range record.Hints {
			clusterID = strings.TrimSpace(clusterID)
			incoming, normalizeErr := normalizePeerHint(rawHint)
			if clusterID == "" || normalizeErr != nil {
				c.logger.WithFields(map[string]interface{}{"key": key, "peer_cluster": clusterID}).Warn("Ignoring invalid peer in v2 hint contribution")
				continue
			}
			current, exists := selected[clusterID]
			if !exists {
				selected[clusterID] = selectedPeerHint{hint: incoming, contributorID: record.ContributorID, publishedAt: record.PublishedAtUnixMilli, unrestricted: incoming.AlwaysOn && len(incoming.Tenants) == 0}
				continue
			}
			incomingUnrestricted := incoming.AlwaysOn && len(incoming.Tenants) == 0
			if current.unrestricted || incomingUnrestricted {
				current.hint.Tenants = nil
				current.unrestricted = true
			} else {
				tenantSet := make(map[string]struct{}, len(current.hint.Tenants)+len(incoming.Tenants))
				for _, tenantID := range current.hint.Tenants {
					tenantSet[tenantID] = struct{}{}
				}
				for _, tenantID := range incoming.Tenants {
					tenantSet[tenantID] = struct{}{}
				}
				current.hint.Tenants = current.hint.Tenants[:0]
				for tenantID := range tenantSet {
					current.hint.Tenants = append(current.hint.Tenants, tenantID)
				}
				slices.Sort(current.hint.Tenants)
			}
			incomingStronger := incoming.AlwaysOn && !current.hint.AlwaysOn
			incomingNewer := incoming.AlwaysOn == current.hint.AlwaysOn && (record.PublishedAtUnixMilli > current.publishedAt ||
				(record.PublishedAtUnixMilli == current.publishedAt && record.ContributorID > current.contributorID))
			if incomingStronger || incomingNewer {
				current.hint.Addr = incoming.Addr
				current.hint.Addrs = incoming.Addrs
				current.hint.ControlCellID = incoming.ControlCellID
				current.contributorID = record.ContributorID
				current.publishedAt = record.PublishedAtUnixMilli
			}
			current.hint.AlwaysOn = current.hint.AlwaysOn || incoming.AlwaysOn
			selected[clusterID] = current
		}
	}
	hints := make(map[string]PeerHint, len(selected))
	for clusterID, selectedHint := range selected {
		hints[clusterID] = selectedHint.hint
	}
	return hints, nil
}

func (c *RemoteEdgeCache) scanKeys(ctx context.Context, pattern string) ([]string, error) {
	var keys []string
	var cursor uint64
	for {
		batch, next, err := c.client.Scan(ctx, cursor, pattern, 100).Result()
		if err != nil {
			return nil, err
		}
		keys = append(keys, batch...)
		cursor = next
		if cursor == 0 {
			return keys, nil
		}
	}
}

// --- scan helper ---

// scanEntries scans Redis keys matching a pattern and unmarshals each value.
func scanEntries[T any](ctx context.Context, client goredis.UniversalClient, pattern string) ([]*T, error) {
	return scanEntriesMode[T](ctx, client, pattern, false)
}

func scanEntriesMode[T any](ctx context.Context, client goredis.UniversalClient, pattern string, strict bool) ([]*T, error) {
	var entries []*T
	var cursor uint64
	for {
		keys, nextCursor, err := client.Scan(ctx, cursor, pattern, 100).Result()
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", pattern, err)
		}
		if len(keys) > 0 {
			vals, err := client.MGet(ctx, keys...).Result()
			if err != nil {
				return nil, fmt.Errorf("mget: %w", err)
			}
			for _, val := range vals {
				if val == nil {
					continue
				}
				s, ok := val.(string)
				if !ok {
					if strict {
						return nil, errors.New("invalid replication cache value")
					}
					continue
				}
				var entry T
				if err := json.Unmarshal([]byte(s), &entry); err != nil {
					if strict {
						return nil, fmt.Errorf("decode replication cache value: %w", err)
					}
					continue
				}
				entries = append(entries, &entry)
			}
		}
		cursor = nextCursor
		if cursor == 0 {
			break
		}
	}
	return entries, nil
}

// --- Remote Live Streams (cross-cluster ingest dedup; 30s live, 1h offline fence) ---

// RemoteLiveStreamEntry records that a stream is live on a peer cluster.
type RemoteLiveStreamEntry struct {
	ClusterID      string `json:"cluster_id"`
	TenantID       string `json:"tenant_id"`
	SourceRevision int64  `json:"source_revision"`
	UpdatedAt      int64  `json:"updated_at"`
}

var applyRemoteStreamLifecycleScript = goredis.NewScript(`
local current = redis.call('get', KEYS[1])
if current then
  local current_revision = string.sub(current, 1, 20)
  local current_state = string.match(current, '^%d+:(%a+):')
  if not current_state then
    return redis.error_reply('malformed remote lifecycle fence')
  end
  if ARGV[1] < current_revision then
    return 0
  end
  if ARGV[1] == current_revision and current_state == 'offline' and ARGV[2] == 'live' then
    return 0
  end
end
redis.call('psetex', KEYS[1], ARGV[4], ARGV[3])
redis.call('sadd', KEYS[2], ARGV[5])
redis.call('pexpire', KEYS[2], ARGV[6])
return 1
`)

// ApplyRemoteStreamLifecycle atomically accepts only current lifecycle revisions. Offline wins an
// equal-revision tie so a delayed live heartbeat cannot resurrect a generation after its close.
func (c *RemoteEdgeCache) ApplyRemoteStreamLifecycle(ctx context.Context, tenantID, internalName string, entry *RemoteLiveStreamEntry, isLive bool) (bool, error) {
	tenantID = strings.TrimSpace(tenantID)
	internalName = strings.TrimSpace(internalName)
	if entry == nil || tenantID == "" || internalName == "" || strings.TrimSpace(entry.ClusterID) == "" ||
		strings.TrimSpace(entry.TenantID) != tenantID || entry.SourceRevision <= 0 {
		return false, errors.New("remote stream lifecycle requires cluster, tenant, stream, and positive source revision")
	}
	originClusterID := strings.TrimSpace(entry.ClusterID)
	normalized := *entry
	normalized.ClusterID = originClusterID
	normalized.TenantID = tenantID
	data, err := json.Marshal(&normalized)
	if err != nil {
		return false, fmt.Errorf("marshal remote live stream: %w", err)
	}
	state := "offline"
	ttl := remoteOfflineFenceTTL
	if isLive {
		state = "live"
		ttl = remoteLiveStreamTTL
	}
	revision := fmt.Sprintf("%020d", entry.SourceRevision)
	value := revision + ":" + state + ":" + string(data)
	originKey := c.keyRemoteLiveStream(tenantID, internalName, originClusterID)
	originsKey := c.keyRemoteLiveStreamOrigins(tenantID, internalName)
	applied, err := applyRemoteStreamLifecycleScript.Run(ctx, c.client, []string{originKey, originsKey},
		revision, state, value, ttl.Milliseconds(), originClusterID, remoteOfflineFenceTTL.Milliseconds()).Int64()
	if err != nil {
		return false, fmt.Errorf("apply remote stream lifecycle: %w", err)
	}
	return applied == 1, nil
}

// GetRemoteLiveStream returns the peer cluster where a stream is live, or nil.
func (c *RemoteEdgeCache) GetRemoteLiveStream(ctx context.Context, tenantID, internalName string) (*RemoteLiveStreamEntry, error) {
	tenantID = strings.TrimSpace(tenantID)
	internalName = strings.TrimSpace(internalName)
	if tenantID == "" || internalName == "" {
		return nil, nil
	}
	originsKey := c.keyRemoteLiveStreamOrigins(tenantID, internalName)
	originClusterIDs, err := c.client.SMembers(ctx, originsKey).Result()
	if err != nil {
		return nil, fmt.Errorf("get remote live stream origins: %w", err)
	}
	if len(originClusterIDs) == 0 {
		return nil, nil
	}
	slices.Sort(originClusterIDs)
	keys := make([]string, len(originClusterIDs))
	for i, originClusterID := range originClusterIDs {
		keys[i] = c.keyRemoteLiveStream(tenantID, internalName, originClusterID)
	}
	values, err := c.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("get remote live streams: %w", err)
	}
	var live *RemoteLiveStreamEntry
	for i, value := range values {
		if value == nil {
			continue
		}
		encoded, ok := value.(string)
		if !ok {
			return nil, errors.New("unmarshal remote live stream: non-string lifecycle fence")
		}
		entry, isLive, decodeErr := decodeRemoteStreamLifecycle(encoded, tenantID, originClusterIDs[i])
		if decodeErr != nil {
			return nil, decodeErr
		}
		if isLive && live == nil {
			live = entry
		}
	}
	return live, nil
}

func decodeRemoteStreamLifecycle(data, tenantID, originClusterID string) (*RemoteLiveStreamEntry, bool, error) {
	parts := strings.SplitN(data, ":", 3)
	if len(parts) != 3 || (parts[1] != "live" && parts[1] != "offline") {
		return nil, false, errors.New("unmarshal remote live stream: malformed lifecycle fence")
	}
	revision, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || revision <= 0 {
		return nil, false, errors.New("unmarshal remote live stream: malformed source revision")
	}
	var entry RemoteLiveStreamEntry
	if err := json.Unmarshal([]byte(parts[2]), &entry); err != nil {
		return nil, false, fmt.Errorf("unmarshal remote live stream: %w", err)
	}
	if entry.SourceRevision != revision || entry.TenantID != tenantID || entry.ClusterID != originClusterID {
		return nil, false, errors.New("unmarshal remote live stream: lifecycle identity mismatch")
	}
	return &entry, parts[1] == "live", nil
}

// --- Remote Artifact Locations (hot artifacts on peer edges, TTL 90s) ---

const remoteArtifactTTL = 90 * time.Second

// RemoteArtifactEntry records a hot artifact on a specific edge node of a peer cluster.
type RemoteArtifactEntry struct {
	ArtifactHash string  `json:"artifact_hash"`
	ArtifactType string  `json:"artifact_type"`
	PeerCluster  string  `json:"peer_cluster"`
	NodeID       string  `json:"node_id"`
	BaseURL      string  `json:"base_url"`
	SizeBytes    uint64  `json:"size_bytes"`
	AccessCount  uint32  `json:"access_count"`
	LastAccessed int64   `json:"last_accessed"`
	GeoLat       float64 `json:"geo_lat"`
	GeoLon       float64 `json:"geo_lon"`
	UpdatedAt    int64   `json:"updated_at"`
	TenantID     string  `json:"tenant_id,omitempty"`
}

func (c *RemoteEdgeCache) keyRemoteArtifact(peerClusterID, artifactHash, nodeID string) string {
	return fmt.Sprintf("{%s}:remote_artifacts:%s:%s:%s", c.clusterID, peerClusterID, artifactHash, nodeID)
}

func (c *RemoteEdgeCache) keyRemoteArtifactGlob() string {
	return fmt.Sprintf("{%s}:remote_artifacts:*", c.clusterID)
}

// SetRemoteArtifact stores a remote artifact location from a peer.
func (c *RemoteEdgeCache) SetRemoteArtifact(ctx context.Context, peerClusterID string, entry *RemoteArtifactEntry) error {
	entry.PeerCluster = peerClusterID
	data, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("marshal remote artifact: %w", err)
	}
	key := c.keyRemoteArtifact(peerClusterID, entry.ArtifactHash, entry.NodeID)
	return c.client.Set(ctx, key, data, remoteArtifactTTL).Err()
}

// GetRemoteArtifacts returns all peer-cluster locations for a given artifact hash.
// Scans across all peer prefixes: {cluster}:remote_artifacts:*:{hash}
func (c *RemoteEdgeCache) GetRemoteArtifacts(ctx context.Context, artifactHash string) ([]*RemoteArtifactEntry, error) {
	pattern := fmt.Sprintf("{%s}:remote_artifacts:*:%s:*", c.clusterID, artifactHash)
	return scanEntries[RemoteArtifactEntry](ctx, c.client, pattern)
}

// GetAllRemoteArtifacts returns all cached remote artifacts across all peers.
func (c *RemoteEdgeCache) GetAllRemoteArtifacts(ctx context.Context) ([]*RemoteArtifactEntry, error) {
	return scanEntries[RemoteArtifactEntry](ctx, c.client, c.keyRemoteArtifactGlob())
}

// --- Active stream-to-peer membership ---

const streamPeerMembershipVersion = uint32(2)

func (c *RemoteEdgeCache) keyStreamPeerMemberships() string {
	return fmt.Sprintf("{%s}:stream_peer_memberships:v2", c.clusterID)
}

func (c *RemoteEdgeCache) keyStreamPeerMembershipRevisions() string {
	return fmt.Sprintf("{%s}:stream_peer_membership_revisions:v2", c.clusterID)
}

func (c *RemoteEdgeCache) keyStreamPeerMembershipGenerations() string {
	return fmt.Sprintf("{%s}:stream_peer_membership_generations:v2", c.clusterID)
}

func (c *RemoteEdgeCache) keyStreamPeerMembershipStates() string {
	return fmt.Sprintf("{%s}:stream_peer_membership_states:v2", c.clusterID)
}

type StreamPeerTarget struct {
	ClusterID string `json:"cluster_id"`
	Addr      string `json:"addr"`
	AlwaysOn  bool   `json:"always_on,omitempty"`
	// ControlCellID lets every replica map a control cell to this address from
	// stream-scoped membership, not only from the leader's Quartermaster snapshot.
	ControlCellID string `json:"control_cell_id,omitempty"`
}

type StreamPeerMembership struct {
	Version          uint32             `json:"version"`
	StreamName       string             `json:"stream_name"`
	TenantID         string             `json:"tenant_id"`
	SourceGeneration string             `json:"source_generation"`
	SourceRevision   int64              `json:"source_revision"`
	Active           bool               `json:"active"`
	EndedAtUnixMilli int64              `json:"ended_at_unix_milli,omitempty"`
	Peers            []StreamPeerTarget `json:"peers"`
}

func normalizeStreamPeerMembership(record StreamPeerMembership) (StreamPeerMembership, error) {
	record.Version = streamPeerMembershipVersion
	record.StreamName = strings.TrimSpace(record.StreamName)
	record.TenantID = strings.TrimSpace(record.TenantID)
	record.SourceGeneration = strings.TrimSpace(record.SourceGeneration)
	if record.StreamName == "" || record.TenantID == "" || record.SourceGeneration == "" || record.SourceRevision <= 0 {
		return StreamPeerMembership{}, errors.New("stream peer membership requires stream, tenant, generation, and positive revision")
	}
	seen := make(map[string]StreamPeerTarget, len(record.Peers))
	peers := make([]StreamPeerTarget, 0, len(record.Peers))
	for _, peer := range record.Peers {
		peer.ClusterID = strings.TrimSpace(peer.ClusterID)
		peer.Addr = strings.TrimSpace(peer.Addr)
		if peer.ClusterID == "" || peer.Addr == "" {
			return StreamPeerMembership{}, errors.New("stream peer membership contains an incomplete peer")
		}
		if existing, ok := seen[peer.ClusterID]; ok {
			if existing.Addr != peer.Addr || existing.AlwaysOn != peer.AlwaysOn {
				return StreamPeerMembership{}, fmt.Errorf("stream peer membership has conflicting peer %s", peer.ClusterID)
			}
			continue
		}
		seen[peer.ClusterID] = peer
		peers = append(peers, peer)
	}
	slices.SortFunc(peers, func(a, b StreamPeerTarget) int { return strings.Compare(a.ClusterID, b.ClusterID) })
	if !record.Active && len(peers) != 0 {
		return StreamPeerMembership{}, errors.New("ended stream peer membership cannot retain peers")
	}
	if record.Active && record.EndedAtUnixMilli != 0 {
		return StreamPeerMembership{}, errors.New("active stream peer membership cannot have an ended timestamp")
	}
	if !record.Active && record.EndedAtUnixMilli <= 0 {
		return StreamPeerMembership{}, errors.New("ended stream peer membership requires an ended timestamp")
	}
	record.Peers = peers
	return record, nil
}

var setStreamPeerMembershipRevisioned = goredis.NewScript(`
local current_revision = redis.call('HGET', KEYS[2], ARGV[1])
if current_revision then
  if ARGV[2] < current_revision then
    return 0
  end
  if ARGV[2] == current_revision then
    if redis.call('HGET', KEYS[3], ARGV[1]) ~= ARGV[3] then
      return -1
    end
    if redis.call('HGET', KEYS[4], ARGV[1]) == 'ended' then
      return 0
    end
    if redis.call('HGET', KEYS[1], ARGV[1]) ~= ARGV[4] then
      return -1
    end
    return 2
  end
end
redis.call('HSET', KEYS[1], ARGV[1], ARGV[4])
redis.call('HSET', KEYS[2], ARGV[1], ARGV[2])
redis.call('HSET', KEYS[3], ARGV[1], ARGV[3])
redis.call('HSET', KEYS[4], ARGV[1], 'active')
return 1
`)

var endStreamPeerMembershipRevisioned = goredis.NewScript(`
local current_revision = redis.call('HGET', KEYS[2], ARGV[1])
if current_revision then
  if ARGV[2] < current_revision then
    return 0
  end
  if ARGV[2] == current_revision then
    if redis.call('HGET', KEYS[3], ARGV[1]) ~= ARGV[3] then
      return -1
    end
    if redis.call('HGET', KEYS[4], ARGV[1]) == 'ended' then
      return 2
    end
  end
end
redis.call('HSET', KEYS[1], ARGV[1], ARGV[4])
redis.call('HSET', KEYS[2], ARGV[1], ARGV[2])
redis.call('HSET', KEYS[3], ARGV[1], ARGV[3])
redis.call('HSET', KEYS[4], ARGV[1], 'ended')
return 1
`)

func streamPeerRevisionToken(revision int64) string {
	return fmt.Sprintf("%020d", revision)
}

// SetStreamPeerMembership atomically replaces one generation's complete membership, including an
// empty set. A lower revision or an ended equal revision is stale and cannot restore authority.
func (c *RemoteEdgeCache) SetStreamPeerMembership(ctx context.Context, record StreamPeerMembership) (bool, error) {
	record.Active = true
	record.EndedAtUnixMilli = 0
	normalized, err := normalizeStreamPeerMembership(record)
	if err != nil {
		return false, err
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return false, fmt.Errorf("marshal stream peer membership: %w", err)
	}
	result, err := setStreamPeerMembershipRevisioned.Run(ctx, c.client, []string{
		c.keyStreamPeerMemberships(), c.keyStreamPeerMembershipRevisions(),
		c.keyStreamPeerMembershipGenerations(), c.keyStreamPeerMembershipStates(),
	}, normalized.StreamName, streamPeerRevisionToken(normalized.SourceRevision), normalized.SourceGeneration, raw).Int64()
	if err != nil {
		return false, fmt.Errorf("persist stream peer membership: %w", err)
	}
	if result < 0 {
		return false, errors.New("stream peer membership revision has conflicting generation or payload")
	}
	return result > 0, nil
}

// EndStreamPeerMembership retains a revision tombstone. Deleting the field would let a delayed
// TrackStream for the ended generation recreate non-expiring peer authority.
func (c *RemoteEdgeCache) EndStreamPeerMembership(ctx context.Context, record StreamPeerMembership) (bool, error) {
	record.Active = false
	record.Peers = nil
	if record.EndedAtUnixMilli <= 0 {
		record.EndedAtUnixMilli = time.Now().UnixMilli()
	}
	normalized, err := normalizeStreamPeerMembership(record)
	if err != nil {
		return false, err
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return false, fmt.Errorf("marshal ended stream peer membership: %w", err)
	}
	result, err := endStreamPeerMembershipRevisioned.Run(ctx, c.client, []string{
		c.keyStreamPeerMemberships(), c.keyStreamPeerMembershipRevisions(),
		c.keyStreamPeerMembershipGenerations(), c.keyStreamPeerMembershipStates(),
	}, normalized.StreamName, streamPeerRevisionToken(normalized.SourceRevision), normalized.SourceGeneration, raw).Int64()
	if err != nil {
		return false, fmt.Errorf("end stream peer membership: %w", err)
	}
	if result < 0 {
		return false, errors.New("ended stream peer membership revision has conflicting generation")
	}
	return result > 0, nil
}

const purgeEndedStreamPeerMembershipLua = `
if redis.call('HGET', KEYS[2], ARGV[1]) ~= ARGV[2] then
  return 0
end
if redis.call('HGET', KEYS[3], ARGV[1]) ~= ARGV[3] then
  return 0
end
if redis.call('HGET', KEYS[4], ARGV[1]) ~= 'ended' then
  return 0
end
redis.call('HDEL', KEYS[1], ARGV[1])
redis.call('HDEL', KEYS[2], ARGV[1])
redis.call('HDEL', KEYS[3], ARGV[1])
redis.call('HDEL', KEYS[4], ARGV[1])
return 1
`

// ScanEndedStreamPeerMemberships advances through the lightweight state hash and loads only ended
// payloads from the scanned page. Callers retain the cursor between bounded cleanup passes.
func (c *RemoteEdgeCache) ScanEndedStreamPeerMemberships(ctx context.Context, cursor uint64, count int64) ([]StreamPeerMembership, uint64, error) {
	if count <= 0 {
		count = 64
	}
	fields, next, err := c.client.HScan(ctx, c.keyStreamPeerMembershipStates(), cursor, "*", count).Result()
	if err != nil {
		return nil, cursor, fmt.Errorf("scan ended stream peer memberships: %w", err)
	}
	endedNames := make([]string, 0, len(fields)/2)
	for index := 0; index+1 < len(fields); index += 2 {
		if fields[index+1] == "ended" {
			endedNames = append(endedNames, fields[index])
		}
	}
	if len(endedNames) == 0 {
		return nil, next, nil
	}
	values, err := c.client.HMGet(ctx, c.keyStreamPeerMemberships(), endedNames...).Result()
	if err != nil {
		return nil, cursor, fmt.Errorf("load ended stream peer memberships: %w", err)
	}
	records := make([]StreamPeerMembership, 0, len(values))
	for index, value := range values {
		if value == nil {
			continue
		}
		raw, ok := value.(string)
		if !ok {
			return nil, cursor, fmt.Errorf("ended stream peer membership %s has non-string payload", endedNames[index])
		}
		var record StreamPeerMembership
		if err = json.Unmarshal([]byte(raw), &record); err != nil {
			return nil, cursor, fmt.Errorf("decode ended stream peer membership %s: %w", endedNames[index], err)
		}
		if record.Version != streamPeerMembershipVersion {
			return nil, cursor, fmt.Errorf("ended stream peer membership %s has version %d", endedNames[index], record.Version)
		}
		record, err = normalizeStreamPeerMembership(record)
		if err != nil {
			return nil, cursor, fmt.Errorf("validate ended stream peer membership %s: %w", endedNames[index], err)
		}
		if !record.Active && record.StreamName == endedNames[index] {
			records = append(records, record)
		}
	}
	return records, next, nil
}

// PurgeEndedStreamPeerMemberships pipelines exact-revision deletions. Each Lua command removes all
// four fields only while its revision/generation is still ended, so a concurrent successor wins.
func (c *RemoteEdgeCache) PurgeEndedStreamPeerMemberships(ctx context.Context, records []StreamPeerMembership) (int, error) {
	pipe := c.client.Pipeline()
	commands := make([]*goredis.Cmd, 0, len(records))
	for _, record := range records {
		if record.Active {
			return 0, errors.New("cannot purge an active stream peer membership")
		}
		normalized, err := normalizeStreamPeerMembership(record)
		if err != nil {
			return 0, err
		}
		commands = append(commands, pipe.Eval(ctx, purgeEndedStreamPeerMembershipLua, []string{
			c.keyStreamPeerMemberships(), c.keyStreamPeerMembershipRevisions(),
			c.keyStreamPeerMembershipGenerations(), c.keyStreamPeerMembershipStates(),
		}, normalized.StreamName, streamPeerRevisionToken(normalized.SourceRevision), normalized.SourceGeneration))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, fmt.Errorf("purge ended stream peer memberships: %w", err)
	}
	purged := 0
	for _, command := range commands {
		result, err := command.Int64()
		if err != nil {
			return purged, fmt.Errorf("read ended stream peer membership purge result: %w", err)
		}
		if result > 0 {
			purged++
		}
	}
	return purged, nil
}

// LoadAllStreamPeerMemberships reads one atomic Redis hash snapshot. Any invalid field rejects the
// complete reconstruction, so a leader never installs partial authority.
func (c *RemoteEdgeCache) LoadAllStreamPeerMemberships(ctx context.Context) (map[string]StreamPeerMembership, error) {
	fields, err := c.client.HGetAll(ctx, c.keyStreamPeerMemberships()).Result()
	if err != nil {
		return nil, fmt.Errorf("read stream peer memberships: %w", err)
	}
	result := make(map[string]StreamPeerMembership, len(fields))
	for field, raw := range fields {
		var record StreamPeerMembership
		if decodeErr := json.Unmarshal([]byte(raw), &record); decodeErr != nil {
			return nil, fmt.Errorf("decode stream peer membership %s: %w", field, decodeErr)
		}
		if record.Version != streamPeerMembershipVersion {
			return nil, fmt.Errorf("stream peer membership %s has version %d", field, record.Version)
		}
		record, err = normalizeStreamPeerMembership(record)
		if err != nil {
			return nil, fmt.Errorf("validate stream peer membership %s: %w", field, err)
		}
		if record.StreamName != field {
			return nil, fmt.Errorf("stream peer membership field %s contains stream %s", field, record.StreamName)
		}
		result[field] = record
	}
	return result, nil
}

// PeerClusterIDFromKey extracts the peer cluster ID from a remote_replications
// key. Returns empty string if the key doesn't match.
func PeerClusterIDFromKey(key string) string {
	parts := strings.Split(key, ":")
	if len(parts) < 4 || parts[1] != "remote_replications" {
		return ""
	}
	return parts[3] // {c}:remote_replications:{stream}:{peer}
}
