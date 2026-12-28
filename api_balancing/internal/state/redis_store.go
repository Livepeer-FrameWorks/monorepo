package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
	pkgredis "github.com/Livepeer-FrameWorks/monorepo/pkg/redis"

	goredis "github.com/redis/go-redis/v9"
)

const connOwnerTTL = 60 * time.Second

var ErrConnOwnerMissing = errors.New("conn owner key missing")

// deleteConnOwnerIfMatch atomically deletes the key only if its value still
// matches expectedVal, preventing a stale eviction from clobbering a fresh
// owner written by another instance during failover.
var deleteConnOwnerIfMatch = goredis.NewScript(`
if redis.call('get', KEYS[1]) == ARGV[1] then
  return redis.call('del', KEYS[1])
else
  return 0
end
`)

// acquireNodeReapGuard also refuses while a registration that met an earlier guard is waiting to retry, so
// a caller that takes the guard again and again cannot keep a returning node out.
var acquireNodeReapGuard = goredis.NewScript(`
if redis.call('exists', KEYS[1], KEYS[3]) > 0 then return 0 end
if redis.call('set', KEYS[2], ARGV[1], 'NX', 'PX', tonumber(ARGV[2])) then return 1 end
return 0
`)

var releaseNodeReapGuard = goredis.NewScript(`
if redis.call('get', KEYS[1]) == ARGV[1] then return redis.call('del', KEYS[1]) end
return 0
`)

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

var countInWindowScript = goredis.NewScript(`
local n = redis.call('incr', KEYS[1])
if n == 1 then redis.call('pexpire', KEYS[1], ARGV[1]) end
return n
`)

type StateEntity string

type StateOperation string

const (
	StateEntityNode             StateEntity = "node"
	StateEntityNodeReservation  StateEntity = "node_reservation"
	StateEntityNodeStreamCounts StateEntity = "node_stream_counts"
	StateEntityStream           StateEntity = "stream"
	StateEntityStreamInstance   StateEntity = "stream_instance"
	StateEntityArtifact         StateEntity = "artifact"
	// StateEntityNodeMode carries a node's operational mode as its own keyed
	// record. The mode is multi-writer (operator API / orchestrator on any
	// instance) and must not ride the whole-node snapshot: an in-flight
	// heartbeat snapshot marshaled before a mode change would republish the
	// old mode at a newer changelog ID, and the node watermark would then
	// block the (older-ID) mode change.
	StateEntityNodeMode StateEntity = "node_mode"
	// StateEntityPlaybackAuthority announces that a replica applied a signed
	// media or tenant authority. It carries no state: each replica pushes the
	// changed playback grant to the edges whose control streams it holds.
	StateEntityPlaybackAuthority StateEntity = "playback_authority"

	StateOpUpsert StateOperation = "upsert"
	StateOpDelete StateOperation = "delete"
)

type StateChange struct {
	InstanceID string          `json:"instance_id"`
	Entity     StateEntity     `json:"entity"`
	Operation  StateOperation  `json:"operation"`
	StreamName string          `json:"stream_name,omitempty"`
	NodeID     string          `json:"node_id,omitempty"`
	ArtifactID string          `json:"artifact_id,omitempty"`
	Payload    json.RawMessage `json:"payload,omitempty"`
}

type streamInstanceRecord struct {
	InternalName string               `json:"internal_name"`
	NodeID       string               `json:"node_id"`
	State        *StreamInstanceState `json:"state"`
}

// nodeModeRecord is the write-through payload for StateEntityNodeMode.
type nodeModeRecord struct {
	NodeID string              `json:"node_id"`
	Mode   NodeOperationalMode `json:"mode"`
	SetBy  string              `json:"set_by,omitempty"`
	SetAt  time.Time           `json:"set_at"`
	// Version is node_maintenance.mode_version of this mode; 0 from a replica
	// that keeps no versions.
	Version int64 `json:"version,omitempty"`
}

// setNodeModeIfNewerScript replaces a node's mode record unless the stored one
// has the same or a higher version. A record without a version is written as
// before.
var setNodeModeIfNewerScript = goredis.NewScript(`
local version = tonumber(ARGV[2])
if version > 0 then
  local current = redis.call('GET', KEYS[1])
  if current then
    local ok, record = pcall(cjson.decode, current)
    if ok and type(record) == 'table' and tonumber(record['version'] or 0) >= version then
      return 0
    end
  end
end
redis.call('SET', KEYS[1], ARGV[1])
return 1
`)

// setNodeModeIfNewer writes a node's mode record at version and reports
// whether it was written.
func (r *RedisStateStore) setNodeModeIfNewer(ctx context.Context, nodeID string, payload []byte, version int64) (bool, error) {
	written, err := setNodeModeIfNewerScript.Run(ctx, r.client, []string{r.keyNodeMode(nodeID)}, string(payload), version).Int()
	return written == 1, err
}

type NodeArtifactState struct {
	NodeID       string `json:"node_id"`
	ClipHash     string `json:"clip_hash"`
	FilePath     string `json:"file_path"`
	SizeBytes    uint64 `json:"size_bytes"`
	StreamName   string `json:"stream_name,omitempty"`
	ArtifactType string `json:"artifact_type,omitempty"`
	Format       string `json:"format,omitempty"`
}

// stateChangelogMaxLen bounds the state changelog stream. At prod write
// rates (a few entries/second/cluster) this retains hours of history —
// far beyond any realistic consumer downtime.
const stateChangelogMaxLen = 100000

type RedisStateStore struct {
	client    goredis.UniversalClient
	changelog *pkgredis.Changelog[StateChange]
	clusterID string
}

func NewRedisStateStore(client goredis.UniversalClient, clusterID string) *RedisStateStore {
	return &RedisStateStore{
		client:    client,
		changelog: pkgredis.NewChangelog[StateChange](client, fmt.Sprintf("{%s}:state_changelog", clusterID), stateChangelogMaxLen),
		clusterID: clusterID,
	}
}

func (r *RedisStateStore) keyNode(nodeID string) string {
	return fmt.Sprintf("{%s}:nodes:%s", r.clusterID, nodeID)
}
func (r *RedisStateStore) keyStream(streamName string) string {
	return fmt.Sprintf("{%s}:streams:%s", r.clusterID, streamName)
}
func (r *RedisStateStore) keyStreamInstance(streamName, nodeID string) string {
	return fmt.Sprintf("{%s}:stream_instances:%s:%s", r.clusterID, streamName, nodeID)
}
func (r *RedisStateStore) keyArtifact(nodeID string) string {
	return fmt.Sprintf("{%s}:artifacts:%s", r.clusterID, nodeID)
}
func (r *RedisStateStore) keyNodeMode(nodeID string) string {
	return fmt.Sprintf("{%s}:node_mode:%s", r.clusterID, nodeID)
}
func (r *RedisStateStore) keyLease(role string) string {
	return fmt.Sprintf("{%s}:lease:%s", r.clusterID, role)
}

func (r *RedisStateStore) setJSON(ctx context.Context, key string, value any) error {
	bytes, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return r.client.Set(ctx, key, bytes, 0).Err()
}

func (r *RedisStateStore) setJSONRaw(ctx context.Context, key string, payload []byte) error {
	return r.client.Set(ctx, key, payload, 0).Err()
}

func (r *RedisStateStore) TryAcquireLease(ctx context.Context, role, owner string, ttl time.Duration) (bool, error) {
	if owner == "" {
		return false, nil
	}
	key := r.keyLease(role)
	ok, err := r.client.SetNX(ctx, key, owner, ttl).Result()
	if err != nil {
		return false, err
	}
	if ok {
		return true, nil
	}
	current, err := r.client.Get(ctx, key).Result()
	if errors.Is(err, goredis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if current != owner {
		return false, nil
	}
	return r.RenewLease(ctx, role, owner, ttl)
}

func (r *RedisStateStore) RenewLease(ctx context.Context, role, owner string, ttl time.Duration) (bool, error) {
	if owner == "" {
		return false, nil
	}
	result, err := renewLeaseScript.Run(ctx, r.client, []string{r.keyLease(role)}, owner, int64(ttl/time.Millisecond)).Int64()
	return err == nil && result == 1, err
}

func (r *RedisStateStore) ReleaseLease(ctx context.Context, role, owner string) error {
	if owner == "" {
		return nil
	}
	return releaseLeaseScript.Run(ctx, r.client, []string{r.keyLease(role)}, owner).Err()
}

// CountPlaybackWebhookTest counts one webhook call of the playback access
// tester for the tenant and returns the calls counted since the window's first.
func (r *RedisStateStore) CountPlaybackWebhookTest(ctx context.Context, tenantID string, window time.Duration) (int64, error) {
	key := fmt.Sprintf("{%s}:playback_webhook_tests:%s", r.clusterID, tenantID)
	return countInWindowScript.Run(ctx, r.client, []string{key}, window.Milliseconds()).Int64()
}

func (r *RedisStateStore) SetNode(nodeID string, state *NodeState) error {
	return r.setJSON(context.Background(), r.keyNode(nodeID), state)
}

func (r *RedisStateStore) GetAllNodes() (map[string]*NodeState, error) {
	return r.GetAllNodesContext(context.Background())
}

func (r *RedisStateStore) GetAllNodesContext(ctx context.Context) (map[string]*NodeState, error) {
	return scanRedisKeyedMapContext(ctx, r, "{"+r.clusterID+"}:nodes:*", func(_, data string) (*NodeState, string, error) {
		var n NodeState
		if err := json.Unmarshal([]byte(data), &n); err != nil {
			return nil, "", err
		}
		return &n, n.NodeID, nil
	})
}

func (r *RedisStateStore) DeleteNode(nodeID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	nodeErr := r.client.Del(ctx, r.keyNode(nodeID)).Err()
	_, reservationErr := r.mutateBandwidth(ctx, "evict", "", nodeID, "", bandwidthReservation{}, capacity.Link{}, 0, time.Now())
	return errors.Join(nodeErr, reservationErr)
}

func (r *RedisStateStore) GetAllNodeModes() (map[string]*nodeModeRecord, error) {
	return scanRedisMap(r, "{"+r.clusterID+"}:node_mode:*", func(data string) (*nodeModeRecord, string, error) {
		var rec nodeModeRecord
		if err := json.Unmarshal([]byte(data), &rec); err != nil {
			return nil, "", err
		}
		return &rec, rec.NodeID, nil
	})
}

func (r *RedisStateStore) DeleteNodeMode(nodeID string) error {
	return r.client.Del(context.Background(), r.keyNodeMode(nodeID)).Err()
}

func (r *RedisStateStore) SetStream(name string, state *StreamState) error {
	return r.setJSON(context.Background(), r.keyStream(name), state)
}

func (r *RedisStateStore) GetAllStreams() (map[string]*StreamState, error) {
	return scanRedisMap(r, "{"+r.clusterID+"}:streams:*", func(data string) (*StreamState, string, error) {
		var s StreamState
		if err := json.Unmarshal([]byte(data), &s); err != nil {
			return nil, "", err
		}
		return &s, s.InternalName, nil
	})
}

func (r *RedisStateStore) DeleteStream(name string) error {
	return r.client.Del(context.Background(), r.keyStream(name)).Err()
}

func (r *RedisStateStore) SetStreamInstance(name, nodeID string, state *StreamInstanceState) error {
	rec := streamInstanceRecord{InternalName: name, NodeID: nodeID, State: state}
	return r.setJSON(context.Background(), r.keyStreamInstance(name, nodeID), rec)
}

func (r *RedisStateStore) GetAllStreamInstances() (map[string]map[string]*StreamInstanceState, error) {
	prefix := "{" + r.clusterID + "}:stream_instances:"
	records, err := scanRedisKeyedMap(r, prefix+"*", func(key, data string) (*streamInstanceRecord, string, error) {
		if strings.HasSuffix(key, ":") {
			// The key names no node: no report updates it and it never expires.
			return nil, "", r.client.Del(context.Background(), key).Err()
		}
		var rec streamInstanceRecord
		if err := json.Unmarshal([]byte(data), &rec); err != nil {
			return nil, "", err
		}
		if rec.State == nil {
			// A bare instance names its node but not its stream; the key
			// names both.
			var state StreamInstanceState
			if err := json.Unmarshal([]byte(data), &state); err != nil {
				return nil, "", err
			}
			streamName, found := strings.CutSuffix(strings.TrimPrefix(key, prefix), ":"+state.NodeID)
			if !found || state.NodeID == "" || streamName == "" {
				return nil, "", fmt.Errorf("stream instance key %q does not name its stream and node", key)
			}
			rec = streamInstanceRecord{InternalName: streamName, NodeID: state.NodeID, State: &state}
		}
		if rec.InternalName == "" || rec.NodeID == "" {
			return nil, "", fmt.Errorf("stream instance record under %q has no stream or node", key)
		}
		return &rec, rec.InternalName + ":" + rec.NodeID, nil
	})
	if err != nil {
		return nil, err
	}
	result := make(map[string]map[string]*StreamInstanceState)
	for key, rec := range records {
		parts := strings.SplitN(key, ":", 2)
		if len(parts) != 2 {
			continue
		}
		if result[parts[0]] == nil {
			result[parts[0]] = make(map[string]*StreamInstanceState)
		}
		result[parts[0]][parts[1]] = rec.State
	}
	return result, nil
}

func (r *RedisStateStore) DeleteStreamInstance(name, nodeID string) error {
	return r.client.Del(context.Background(), r.keyStreamInstance(name, nodeID)).Err()
}

// NodeArtifactSnapshot is the WHOLE-NODE report ENVELOPE stored in Redis and carried on the changelog.
// Its (Fence, Seq) ordering identity is present even for an EMPTY inventory — so an authoritative
// "node holds nothing" report can be ordered against a newer report and cannot clear it, and its
// order can be restored on rehydration. This is the durable unit; the artifacts key value and the
// changelog Payload are both the marshaled envelope.
type NodeArtifactSnapshot struct {
	NodeID string `json:"node_id"`
	Fence  int64  `json:"fence"`
	Seq    int64  `json:"seq"`
	// Ready replicates the artifact-readiness cordon across HA peers and restarts: a published envelope
	// is an accepted VERSIONED complete inventory from the owning connection, so Ready=true, and peers
	// applying it (or an instance rehydrating it) mark the node artifact-ready. Without it a non-owner
	// Foghorn holds the correct inventory but permanently cordons the node from artifact routing.
	Ready     bool                 `json:"ready"`
	Artifacts []*NodeArtifactState `json:"artifacts"`
}

// setNodeArtifactsFenced ATOMICALLY, in ONE Lua operation: compares the report's (fence, seq) against
// the node's stored watermark and, ONLY when it strictly wins, writes the envelope value (KEYS[1]),
// advances the watermark (KEYS[2]), AND appends the changelog entry (XADD KEYS[3]). Doing all three
// in one script closes the CAS-then-publish gap where a stalled old owner could win the CAS and later
// publish a stale (empty) snapshot after a newer owner. A positive fence is required (return -1
// otherwise). seq==0 is the fenced TAKEOVER MARKER (a new owner's Ready=false cordon before its first
// report): it wins over any lower fence and loses to a real report (seq>=1) of the same fence, so a
// reconnect re-arms the readiness cordon on every replica. Returns 1 applied, 0 stale no-op, -1
// unfenced. The Go-built watermark preserves the exact decimal integers; concatenating Lua numbers
// would format large fences with Lua 5.1's rounded scientific notation.
// ARGV: [envelope, fence, seq, changelogEntry, maxLen, watermark].
var setNodeArtifactsFenced = goredis.NewScript(`
local fence = tonumber(ARGV[2])
local seq = tonumber(ARGV[3])
if fence == nil or seq == nil or fence <= 0 or seq < 0 then
  return -1
end
local cur = redis.call('get', KEYS[2])
if cur then
  local sep = string.find(cur, '-')
  if sep then
    local cf = tonumber(string.sub(cur, 1, sep - 1))
    local cs = tonumber(string.sub(cur, sep + 1))
    if cf ~= nil and cs ~= nil then
      if cf > fence or (cf == fence and cs >= seq) then
        return 0
      end
    end
  end
end
redis.call('set', KEYS[1], ARGV[1])
redis.call('set', KEYS[2], ARGV[6])
redis.call('xadd', KEYS[3], 'MAXLEN', '~', ARGV[5], '*', 'data', ARGV[4])
return 1
`)

// advanceNodeArtifactsFence is setNodeArtifactsFenced for a report whose envelope content the stored
// envelope already holds: the same (fence, seq) compare-and-set, advancing only the watermark, with no
// new envelope value and no changelog entry.
var advanceNodeArtifactsFence = goredis.NewScript(`
local fence = tonumber(ARGV[1])
local seq = tonumber(ARGV[2])
if fence == nil or seq == nil or fence <= 0 or seq < 1 then
  return -1
end
local cur = redis.call('get', KEYS[1])
if cur then
  local sep = string.find(cur, '-')
  if sep then
    local cf = tonumber(string.sub(cur, 1, sep - 1))
    local cs = tonumber(string.sub(cur, sep + 1))
    if cf ~= nil and cs ~= nil then
      if cf > fence or (cf == fence and cs >= seq) then
        return 0
      end
    end
  end
end
redis.call('set', KEYS[1], ARGV[3])
return 1
`)

// AdvanceNodeArtifactsFence runs the fenced (fence, seq) compare-and-set for a report whose inventory the
// stored envelope already holds, advancing only the watermark. applied is false when a newer report or a
// higher fence already won, exactly as for SetNodeArtifactsFenced.
func (r *RedisStateStore) AdvanceNodeArtifactsFence(ctx context.Context, nodeID string, fence, seq int64) (applied bool, err error) {
	if fence <= 0 || seq < 1 {
		return false, ErrUnversionedArtifactWrite
	}
	res, err := advanceNodeArtifactsFence.Run(ctx, r.client,
		[]string{r.keyArtifactWatermark(nodeID)}, fence, seq, fmt.Sprintf("%d-%d", fence, seq),
	).Int64()
	if err != nil {
		return false, err
	}
	if res == -1 {
		return false, ErrUnversionedArtifactWrite
	}
	return res == 1, nil
}

func (r *RedisStateStore) keyArtifactWatermark(nodeID string) string {
	return fmt.Sprintf("{%s}:artifacts_wm:%s", r.clusterID, nodeID)
}

// ErrUnversionedArtifactWrite means a fenced write was attempted without a positive (fence, seq); the
// fenced Redis path has no unversioned bypass.
var ErrUnversionedArtifactWrite = errors.New("fenced artifact write requires a positive (fence, seq)")

// SetNodeArtifactsFenced atomically writes the envelope + watermark + changelog entry under the
// (fence, seq) CAS. envelope is the marshaled NodeArtifactSnapshot (the Redis value); changelogEntry
// is the marshaled StateChange (the XADD payload) — the SAME envelope wrapped as a StateChange so
// peers apply it with its ordering identity. applied is false when a newer report already won.
func (r *RedisStateStore) SetNodeArtifactsFenced(ctx context.Context, nodeID string, envelope, changelogEntry []byte, fence, seq int64) (applied bool, err error) {
	if fence <= 0 || seq < 0 { // seq==0 is the takeover marker; a real report is seq>=1
		return false, ErrUnversionedArtifactWrite
	}
	res, err := setNodeArtifactsFenced.Run(ctx, r.client,
		[]string{r.keyArtifact(nodeID), r.keyArtifactWatermark(nodeID), r.changelog.Key()},
		envelope, fence, seq, changelogEntry, r.changelog.MaxLen(), fmt.Sprintf("%d-%d", fence, seq),
	).Int64()
	if err != nil {
		return false, err
	}
	if res == -1 {
		return false, ErrUnversionedArtifactWrite
	}
	return res == 1, nil
}

// GetAllNodeArtifacts returns each node's stored report envelope (with its ordering identity), for
// rehydration — so the accepted (fence, seq) watermark is restored alongside the artifacts.
func (r *RedisStateStore) GetAllNodeArtifacts() (map[string]*NodeArtifactSnapshot, error) {
	return scanRedisMap(r, "{"+r.clusterID+"}:artifacts:*", func(data string) (*NodeArtifactSnapshot, string, error) {
		var env NodeArtifactSnapshot
		if err := json.Unmarshal([]byte(data), &env); err != nil {
			return nil, "", err
		}
		return &env, env.NodeID, nil
	})
}

// Connection ownership for HA relay: tracks which Foghorn instance holds each node's control stream.
// Value is "instanceID|grpcAddr|fence" so the relay can look up the owner and its fence in a single GET.

func (r *RedisStateStore) keyConnOwner(nodeID string) string {
	return fmt.Sprintf("{%s}:conn_owner:%s", r.clusterID, nodeID)
}

func (r *RedisStateStore) keyNodeReturning(nodeID string) string {
	return fmt.Sprintf("{%s}:conn_returning:%s", r.clusterID, nodeID)
}

func (r *RedisStateStore) keyNodeReapGuard(nodeID string) string {
	return fmt.Sprintf("{%s}:conn_reap_guard:%s", r.clusterID, nodeID)
}

// ConnOwner is the compound value stored in the conn_owner Redis key.
type ConnOwner struct {
	InstanceID string
	GRPCAddr   string
	// Fence is the monotonic control-connection ownership fence (issued by Foghorn at Register from a
	// durable per-node Postgres counter). A reconnect ranks strictly higher, so acquisition is a fenced CAS and a
	// superseded owner loses. Zero for a legacy value written before fencing (treated as lowest).
	Fence int64
}

func encodeConnOwner(instanceID, grpcAddr string, fence int64) string {
	return fmt.Sprintf("%s|%s|%d", instanceID, grpcAddr, fence)
}

func decodeConnOwner(val string) ConnOwner {
	parts := strings.SplitN(val, "|", 3)
	switch len(parts) {
	case 0:
		return ConnOwner{}
	case 1:
		return ConnOwner{InstanceID: parts[0]}
	case 2:
		return ConnOwner{InstanceID: parts[0], GRPCAddr: parts[1]}
	default:
		owner := ConnOwner{InstanceID: parts[0], GRPCAddr: parts[1]}
		if f, err := strconv.ParseInt(parts[2], 10, 64); err == nil {
			owner.Fence = f
		}
		return owner
	}
}

// acquireConnOwnerFenced sets the conn_owner key to the caller iff there is no current owner OR the
// caller's fence is strictly higher than the stored owner's fence. Returns 1 on acquire, 0 when a
// higher-or-equal fence already owns the node (the caller LOST and must close its stream). Refreshes
// the TTL on a same-owner re-acquire. Returns -1 while a retirement guard is held and marks the node as
// returning, which refuses further guards until the node owns its connection or stops retrying.
// ARGV: [value, fence, ttlMillis, protocol, returningMillis].
var acquireConnOwnerFenced = goredis.NewScript(`
if redis.call('exists', KEYS[2]) == 1 then
  redis.call('set', KEYS[4], '1', 'PX', tonumber(ARGV[5]))
  return -1
end
local incoming = tonumber(ARGV[2])
local cur = redis.call('get', KEYS[1])
if cur then
  local a = string.find(cur, '|')
  local b = a and string.find(cur, '|', a + 1)
  local curFence = 0
  if b then curFence = tonumber(string.sub(cur, b + 1)) or 0 end
  if incoming == nil or incoming <= curFence then
    return 0
  end
end
redis.call('set', KEYS[1], ARGV[1], 'PX', tonumber(ARGV[3]))
redis.call('del', KEYS[4])
if ARGV[4] ~= '' then redis.call('set', KEYS[3], ARGV[4], 'PX', tonumber(ARGV[3])) else redis.call('del', KEYS[3]) end
return 1
`)

// refreshConnOwnerFenced renews the TTL only while this instance+fence still owns the key. Returns 1
// on renew, 0 when a higher fence has taken over (caller LOST — close the stream), -1 when the key is
// missing (expired — caller re-acquires). ARGV: [value, fence, ttlMillis].
var refreshConnOwnerFenced = goredis.NewScript(`
local cur = redis.call('get', KEYS[1])
if not cur then
  return -1
end
if cur == ARGV[1] then
  redis.call('pexpire', KEYS[1], tonumber(ARGV[3]))
  if ARGV[4] ~= '' then redis.call('set', KEYS[2], ARGV[4], 'PX', tonumber(ARGV[3])) else redis.call('del', KEYS[2]) end
  return 1
end
local incoming = tonumber(ARGV[2])
local a = string.find(cur, '|')
local b = a and string.find(cur, '|', a + 1)
local curFence = 0
if b then curFence = tonumber(string.sub(cur, b + 1)) or 0 end
if incoming ~= nil and incoming > curFence then
  redis.call('set', KEYS[1], ARGV[1], 'PX', tonumber(ARGV[3]))
  if ARGV[4] ~= '' then redis.call('set', KEYS[2], ARGV[4], 'PX', tonumber(ARGV[3])) else redis.call('del', KEYS[2]) end
  return 1
end
return 0
`)

// AcquireConnOwnerFenced performs the fenced CAS acquire. acquired is false when a higher-or-equal
// fence already owns the node — the caller must reject/close its control stream (fail closed).
func (r *RedisStateStore) AcquireConnOwnerFenced(ctx context.Context, nodeID, instanceID, grpcAddr string, fence int64, protocol ...ConnProtocol) (acquired bool, err error) {
	metadata, err := encodeConnProtocol(fence, protocol)
	if err != nil {
		return false, err
	}
	res, err := acquireConnOwnerFenced.Run(ctx, r.client,
		[]string{r.keyConnOwner(nodeID), r.keyNodeReapGuard(nodeID), r.keyConnOwner(nodeID) + ":protocol", r.keyNodeReturning(nodeID)},
		encodeConnOwner(instanceID, grpcAddr, fence), fence, connOwnerTTL.Milliseconds(), metadata, nodeReturningTTL.Milliseconds(),
	).Int64()
	if err != nil {
		return false, err
	}
	if res == -1 {
		return false, ErrNodeReaping
	}
	return res == 1, nil
}

// nodeReturningTTL keeps new retirement guards off a node whose registration met one, long enough for
// the registration's next attempt.
const nodeReturningTTL = 20 * time.Second

// ErrNodeReaping means an ingest takeover, a session retirement or a node eviction holds the short guard
// that serializes the node's confirmed absence with its database work. No new guard is granted while the
// registering node retries, so it waits for this one at most.
var ErrNodeReaping = errors.New("node disconnect retirement in progress")

// AcquireNodeReapGuard atomically proves conn_owner is absent and that no registration is waiting for
// the node, and blocks a new owner acquisition for the duration of the guarded database work.
func (r *RedisStateStore) AcquireNodeReapGuard(ctx context.Context, nodeID, token string, ttl time.Duration) (bool, error) {
	if nodeID == "" || token == "" {
		return false, errors.New("node reap guard requires node and token")
	}
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	res, err := acquireNodeReapGuard.Run(ctx, r.client,
		[]string{r.keyConnOwner(nodeID), r.keyNodeReapGuard(nodeID), r.keyNodeReturning(nodeID)}, token, ttl.Milliseconds()).Int64()
	if err != nil {
		return false, err
	}
	return res == 1, nil
}

func (r *RedisStateStore) ReleaseNodeReapGuard(ctx context.Context, nodeID, token string) error {
	_, err := releaseNodeReapGuard.Run(ctx, r.client, []string{r.keyNodeReapGuard(nodeID)}, token).Result()
	return err
}

// ErrConnOwnerLost means a higher-fence connection took ownership; the caller must close its stream.
var ErrConnOwnerLost = errors.New("conn owner lost to a higher fence")

// RefreshConnOwnerFenced renews ownership TTL. It returns ErrConnOwnerLost when a higher fence has
// taken over (close the stream) and ErrConnOwnerMissing when the key expired (re-acquire).
func (r *RedisStateStore) RefreshConnOwnerFenced(ctx context.Context, nodeID, instanceID, grpcAddr string, fence int64, protocol ...ConnProtocol) error {
	metadata, err := encodeConnProtocol(fence, protocol)
	if err != nil {
		return err
	}
	res, err := refreshConnOwnerFenced.Run(ctx, r.client,
		[]string{r.keyConnOwner(nodeID), r.keyConnOwner(nodeID) + ":protocol"},
		encodeConnOwner(instanceID, grpcAddr, fence), fence, connOwnerTTL.Milliseconds(), metadata,
	).Int64()
	if err != nil {
		return err
	}
	switch res {
	case 1:
		return nil
	case -1:
		return ErrConnOwnerMissing
	default:
		return ErrConnOwnerLost
	}
}

func (r *RedisStateStore) GetConnOwner(ctx context.Context, nodeID string) (ConnOwner, error) {
	val, err := r.client.Get(ctx, r.keyConnOwner(nodeID)).Result()
	if errors.Is(err, goredis.Nil) {
		return ConnOwner{}, nil
	}
	if err != nil {
		return ConnOwner{}, err
	}
	return decodeConnOwner(val), nil
}

func (r *RedisStateStore) keyNodeIdentityRefused(identityDigest string) string {
	return fmt.Sprintf("{%s}:node_identity_refused:%s", r.clusterID, identityDigest)
}

// MarkNodeIdentityRefused tells every replica in the cell that the control plane refused the node
// key with this digest. The marker only has to outlive each replica's ownership check interval.
func (r *RedisStateStore) MarkNodeIdentityRefused(ctx context.Context, identityDigest string, ttl time.Duration) error {
	return r.client.Set(ctx, r.keyNodeIdentityRefused(identityDigest), 1, ttl).Err()
}

func (r *RedisStateStore) ClearNodeIdentityRefused(ctx context.Context, identityDigest string) error {
	return r.client.Del(ctx, r.keyNodeIdentityRefused(identityDigest)).Err()
}

// GetConnAuthority reads a node's connection owner and whether its key was refused in one command.
func (r *RedisStateStore) GetConnAuthority(ctx context.Context, nodeID, identityDigest string) (owner ConnOwner, refused bool, err error) {
	values, err := r.client.MGet(ctx, r.keyConnOwner(nodeID), r.keyNodeIdentityRefused(identityDigest)).Result()
	if err != nil {
		return ConnOwner{}, false, err
	}
	if raw, ok := values[0].(string); ok {
		owner = decodeConnOwner(raw)
	}
	return owner, values[1] != nil, nil
}

// DeleteConnOwnerIfMatch deletes the conn_owner key only if it still holds the value for the given
// instance AND fence. Matching the fence is what prevents an old connection's disconnect from
// deleting a NEWER connection's ownership after a same-instance reconnect (higher fence).
func (r *RedisStateStore) DeleteConnOwnerIfMatch(ctx context.Context, nodeID, instanceID, grpcAddr string, fence int64) (bool, error) {
	res, err := deleteConnOwnerIfMatch.Run(ctx, r.client,
		[]string{r.keyConnOwner(nodeID)},
		encodeConnOwner(instanceID, grpcAddr, fence),
	).Int64()
	if err != nil {
		return false, err
	}
	return res == 1, nil
}

// PublishStateChange appends the change to the cluster's ordered changelog
// and returns the server-assigned entry ID — the change's logical version.
func (r *RedisStateStore) PublishStateChange(change StateChange) (string, error) {
	return r.PublishStateChangeContext(context.Background(), change)
}

func (r *RedisStateStore) PublishStateChangeContext(ctx context.Context, change StateChange) (string, error) {
	return r.changelog.Append(ctx, change)
}

// ChangelogTail returns the current end of the changelog; reading from it
// yields only changes appended afterwards.
func (r *RedisStateStore) ChangelogTail(ctx context.Context) (string, error) {
	return r.changelog.Tail(ctx)
}

// ReadStateChanges consumes changes after fromID in order until ctx is done.
func (r *RedisStateStore) ReadStateChanges(ctx context.Context, fromID string, handler func(id string, change StateChange)) error {
	return r.changelog.Read(ctx, fromID, handler)
}

type redisScanner[T any] func(data string) (T, string, error)

func scanRedisMap[T any](r *RedisStateStore, pattern string, parser redisScanner[T]) (map[string]T, error) {
	return scanRedisKeyedMap(r, pattern, func(_, data string) (T, string, error) { return parser(data) })
}

// scanRedisKeyedMap is scanRedisMap for values whose identity is in the key.
func scanRedisKeyedMap[T any](r *RedisStateStore, pattern string, parser func(key, data string) (T, string, error)) (map[string]T, error) {
	return scanRedisKeyedMapContext(context.Background(), r, pattern, parser)
}

func scanRedisKeyedMapContext[T any](ctx context.Context, r *RedisStateStore, pattern string, parser func(key, data string) (T, string, error)) (map[string]T, error) {
	cursor := uint64(0)
	result := make(map[string]T)

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		keys, next, err := r.client.Scan(ctx, cursor, pattern, 100).Result()
		if err != nil {
			return nil, err
		}

		for _, key := range keys {
			value, err := r.client.Get(ctx, key).Result()
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if stateLogger != nil {
					stateLogger.WithError(err).WithField("key", key).Warn("Failed to GET redis key during scan")
				}
				continue
			}
			parsed, resultKey, err := parser(key, value)
			if err != nil {
				if stateLogger != nil {
					stateLogger.WithError(err).WithField("key", key).Warn("Failed to parse redis value during scan")
				}
				continue
			}
			if resultKey == "" {
				continue
			}
			result[resultKey] = parsed
		}

		cursor = next
		if cursor == 0 {
			break
		}
	}

	return result, nil
}

// ConnProtocol is registration metadata bound to the same connection fence and
// TTL as ownership. It does not change the owner wire value older replicas read.
type ConnProtocol struct {
	Fence           int64  `json:"fence"`
	ProtocolVersion int32  `json:"protocol_version"`
	ClusterID       string `json:"cluster_id"`
}

func encodeConnProtocol(fence int64, protocol []ConnProtocol) (string, error) {
	if len(protocol) == 0 {
		return "", nil
	}
	if len(protocol) != 1 || protocol[0].ProtocolVersion < 0 {
		return "", errors.New("invalid connection protocol binding")
	}
	value := protocol[0]
	value.Fence = fence
	raw, err := json.Marshal(value)
	return string(raw), err
}

// GetConnOwnerProtocol reads owner and protocol in one Redis command. A stale
// capability document cannot describe a successor connection, even during a
// mixed-version rollout in which an older replica leaves that document behind.
func (r *RedisStateStore) GetConnOwnerProtocol(ctx context.Context, nodeID string) (ConnOwner, ConnProtocol, error) {
	values, err := r.client.MGet(ctx, r.keyConnOwner(nodeID), r.keyConnOwner(nodeID)+":protocol").Result()
	if err != nil {
		return ConnOwner{}, ConnProtocol{}, err
	}
	raw, ownerPresent := values[0].(string)
	if !ownerPresent {
		return ConnOwner{}, ConnProtocol{}, nil
	}
	owner := decodeConnOwner(raw)
	metadata, protocolPresent := values[1].(string)
	if !protocolPresent {
		return owner, ConnProtocol{}, nil
	}
	var protocol ConnProtocol
	if metadata != "" {
		if err := json.Unmarshal([]byte(metadata), &protocol); err != nil {
			return ConnOwner{}, ConnProtocol{}, err
		}
	}
	if owner.InstanceID == "" || owner.Fence <= 0 || protocol.Fence != owner.Fence {
		protocol = ConnProtocol{}
	}
	return owner, protocol, nil
}
