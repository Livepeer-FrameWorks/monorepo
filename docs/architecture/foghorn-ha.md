# Foghorn HA - Redis State Externalization

Foghorn can run as multiple instances per cluster with Redis as the shared state backend. Local stream/node/artifact state mutations write through to Redis, and each instance maintains an in-memory cache synced via an ordered, replayable **changelog** (a Redis Stream per cache) for sub-millisecond local routing reads. Federation, relay ownership, startup rehydration, and peer-address lookup also use Redis directly.

Legacy in-memory state helpers remain available without Redis, but signed-policy placement and federation require the cell's Redis. Configured Redis is never optional at startup: URL, single-node, Sentinel and Cluster topologies connect within the same bounded startup attempts or the process exits before accepting traffic. A transient first ping cannot leave the process serving without placement handlers. The Redis health check fails while the dependency is unreachable and recovers using the same client and installed handlers.

## Architecture

```
                     ┌─────────────────────────────────────┐
                     │          foghorn-redis               │
                     │  (appendonly, shared by all instances)│
                     │                                      │
                     │  {cluster_id}:streams:*              │
                     │  {cluster_id}:nodes:*                │
                     │  {cluster_id}:artifacts:*            │
                     │  {cluster_id}:remote_artifacts:*     │
                     │  {cluster_id}:leader:peer_manager    │
                     │                                      │
                     │  changelogs (Redis Streams):         │
                     │  {cluster_id}:state_changelog        │
                     │  {cluster_id}:registry_changelog     │
                     └────────┬─────────────┬───────────────┘
                              │             │
                    ┌─────────┴───┐   ┌─────┴───────────┐
                    │  Foghorn 1  │   │  Foghorn 2      │
                    │  (leader)   │   │  (replica)      │
                    │             │   │                  │
                    │  In-memory  │   │  In-memory      │
                    │  cache ◄────│───│──► cache         │
                    │  (changelog │   │  (changelog     │
                    │   replay)   │   │   replay)       │
                    └──────┬──────┘   └──────┬──────────┘
                           │                  │
                    ┌──────┴──────┐    ┌──────┴──────┐
                    │ Helmsman A1 │    │ Helmsman A2 │
                    │ Helmsman A2 │    │ Helmsman A3 │
                    └─────────────┘    └─────────────┘
```

## Service Responsibilities

| Component                   | Role                                                                                                                                    | Data                                                                                                                                                                                                              |
| --------------------------- | --------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| StreamStateManager          | In-memory state + Redis write-through. Singleton accessed via `state.DefaultManager()`                                                  | Stream states, node states, artifacts, viewer sessions                                                                                                                                                            |
| RedisStateStore             | Redis CRUD operations, changelog appender/reader (`pkg/redis.Changelog`)                                                                | All `{cluster_id}:*` keys + `{cluster_id}:state_changelog`                                                                                                                                                        |
| PeerManager leader election | Redis SET NX for `{cluster_id}:leader:peer_manager`                                                                                     | Only leader runs PeerChannel connections                                                                                                                                                                          |
| RemoteEdgeCache             | Cross-cluster federation records (Redis). Scope narrowed: stream identity / playback index / active-replication moved to StreamRegistry | `remote_replications`, `remote_live_streams`, `remote_artifacts`, `stream_peer_memberships`                                                                                                                       |
| StreamRegistry              | Unified per-stream identity + per-peer Locations + admission state. Redis-backed with cross-instance changelog replay                   | `registry:source:{internal_name}`, `registry:artifact:{hash}` — federation-fed via UpsertFederatedSource; admission state via MarkSourceActive/Inactive; replication state via MarkReplicating/RecordOutboundPull |
| identity.Resolver           | Single front door for stream/artifact → tenant/cluster attribution; layered state → registry → Commodore (see below)                    | Instance-local negative cache only; positive caching lives in the layers it consults                                                                                                                              |

## Data Flows

### Write Path

```
Helmsman heartbeat → Foghorn instance
  → StreamStateManager.UpdateNodeState(nodeID, state)
  → Write to in-memory map (immediate, sub-ms)
  → Write to Redis: SET {cluster_id}:nodes:{nodeID} → JSON
  → XADD {cluster_id}:state_changelog → StateChange entry (server-assigned ID)
  → Writer records the entry ID as the entity's watermark
  → All other instances XREAD the changelog in order → apply to their in-memory cache
```

State mutation helpers follow this pattern: update in-memory, write-through to Redis (the rehydration source), append to the changelog (the live sync transport).

Identity fields (`NodeID`, `TenantID`, `StreamID`, `PlaybackID`, node `ClusterID`) merge **monotonically** on every path — local writers, replicated changelog entries, and rehydration alike fill blanks but never replace a non-empty value with an empty one. A cold-enrichment write that produced an identity-less entry heals on the next identified event instead of being replicated cluster-wide.

The periodic PostgreSQL `node_outputs` reconciliation is narrower than Redis
state rehydration: it may refresh durable base URL/output metadata, but it never
acts as a heartbeat, marks a node healthy, republishes Redis, or clears runtime
identity/geo. New rows loaded from that projection remain unhealthy until a
real lifecycle event arrives, and retain the durable row timestamp so stale
node removal is not postponed by the reconcile interval. Once this process
evicts such a row, a process-local tombstone suppresses repeated rehydration and
its Redis/DB side effects; only authenticated node activity clears that
tombstone. A newly discovered, unverified repository row emits no DNS delta:
it was never admitted into this process's DNS view, so publishing a withdrawal
would create churn without proving liveness or membership.

### Read Path

```
Viewer request → Foghorn instance (any)
  → LoadBalancer.GetTopNodesWithScores()
  → Reads from in-memory StreamStateManager (sub-ms)
  → Scores nodes using CPU/RAM/BW/GEO weights
  → Returns ranked node list
```

The local viewer-routing scorer reads the in-memory cache. Exact admission uses the shared
Redis bandwidth ledger atomically; Redis is also read for startup rehydration, HA command
relay ownership, and federation caches such as remote replications, remote live streams
and remote artifacts.

### Command Relay (HA Forwarding)

Each Helmsman's bidirectional control stream is pinned to one Foghorn instance. The in-memory connection registry (`registry.conns`) is local — a command targeting a node connected to another instance would silently fail with `ErrNotConnected`.

The command relay solves this: on `ErrNotConnected`, the sending instance looks up who owns the node's stream (from Redis) and forwards the command via gRPC.

```
Control-plane RPC → Foghorn 1
  → Send*(nodeID, cmd)
  → Try local registry → ErrNotConnected (node on Foghorn 2)
  → Redis GET {cluster_id}:conn_owner:{nodeID} → "foghorn-2|10.0.0.5:18019"
  → gRPC ForwardCommand to 10.0.0.5:18019
  → Foghorn 2: SendLocal*(nodeID, cmd) → stream.Send() → Helmsman
```

Loop prevention: the relay handler always calls `SendLocal*` (never `Send*`), so it cannot re-relay.

#### Affected Operations

All 11 push commands that depend on the specific Helmsman stream:

| Severity  | Operation                                       | Impact if unreachable            |
| --------- | ----------------------------------------------- | -------------------------------- |
| Critical  | SendStopSessions                                | Billing: sessions keep running   |
| Critical  | SendDVRStop                                     | Disk fills, recording won't stop |
| Critical  | PushOperationalMode                             | Node ignores drain/maintenance   |
| Critical  | SendConfigSeed (TLS)                            | Stale certs, eventual expiry     |
| Important | SendDVRStart, SendClipPull, SendDtshSyncRequest | Feature doesn't work             |
| Low       | SendClipDelete, SendDVRDelete, SendVodDelete    | Orphan cleanup retries later     |

#### Connection Ownership Keys

| Key                                | Value                                                                 | TTL |
| ---------------------------------- | --------------------------------------------------------------------- | --- |
| `{cluster_id}:conn_owner:{nodeID}` | `instanceID\|grpcAddr\|fence` (e.g., `foghorn-1\|10.0.0.5:18019\|42`) | 60s |

Lifecycle: **fenced-CAS acquired** on Helmsman connect (`AcquireConnOwnerFenced` — takes the key only when the connection's fence is strictly higher than any current owner), refreshed on every heartbeat (`RefreshConnOwnerFenced` — renews only while still owner; returns `ErrConnOwnerLost` to close a superseded stream), deleted on disconnect (matched by instance + fence so an old connection's teardown cannot delete a newer owner). If Foghorn crashes, keys expire within 60s.

#### Address Discovery

Foghorn publishes two addresses with different audiences:

- Quartermaster service registration advertises the internal Foghorn gRPC listener, normally the mesh address on `:18019`, for service-to-service control RPCs, federation, and gRPC health checks.
- Quartermaster token validation can also return the public edge listener, normally `foghorn.<cluster>.<root>:18029`, for edge bootstrap before the node has joined the mesh. Bridge may proxy only that `PreRegisterEdge` bootstrap RPC; tenant/media control flows use Commodore and the internal listener.
- HA relay ownership stores `FOGHORN_RELAY_ADVERTISE_ADDR` in Redis, normally the mesh host on `:18019`. Relay traffic uses the internal gRPC listener and internal CA identity `foghorn.internal`.

Provisioning should set `FOGHORN_RELAY_ADVERTISE_ADDR` from the node's mesh DNS or mesh IP. If it is absent, Foghorn falls back to `FOGHORN_RELAY_ADVERTISE_HOST`, then `FOGHORN_HOST`, then the external advertise host with the internal port.

#### Restart-time node authentication

Quartermaster remains authoritative for first enrollment and for an online
accept/reject decision. After it authenticates a Helmsman fingerprint, Foghorn
persists the canonical node, tenant, and cluster binding in the shared cell
database, bound to a node-held Ed25519 public key and a bounded validity time.
Every reconnect signs the asserted ID, stable fingerprints, timestamp, and a
fresh nonce; the cell durably consumes the nonce before publishing connection
state. If Quartermaster is unavailable during a later reconnect, any Foghorn
replica may recover that exact still-valid key binding locally. The exact stable
signal Quartermaster matched is retained. Network addresses and a
client-asserted node ID are never offline authentication.

For nodes provisioned before the key-binding column existed, a null key is
deliberately unusable for local recovery. The first online machine-ID or MAC
match after upgrade carries the Foghorn-verified registration public key;
Quartermaster atomically fills only a null binding and returns it for equality
checking before Foghorn persists admission. It never replaces a different key,
and a peer-IP-only match never initializes one. Until that online transition
completes, reconnect remains control-plane-dependent.

Fallback is limited to dependency absence and transient gRPC failures such as
`Unavailable`, an open client circuit breaker, or a deadline. `NotFound` and
`PermissionDenied` are authoritative rejections: Foghorn deletes the matching
stored admission and never consults it for that request. This keeps an already
admitted media node operational through a central outage without turning the
cell database into an enrollment or revocation bypass.

The public control listener verifies the node's signed registration before
remote identity work and bounds concurrent pre-authentication Quartermaster
calls. Saturation is treated like temporary authority unavailability for a
still-valid local binding; first enrollment remains online-only. Persist,
load, revoke, and saturation outcomes are exposed through
`foghorn_node_admission_events_total{operation,result}`.

#### Cross-Cluster Interaction

Federation commands (e.g., PrepareArtifact from Cluster A) land on a random Foghorn instance in Cluster B via DNS load balancing. If that instance doesn't hold the target node's stream, the relay transparently forwards to the correct instance within Cluster B. Federation callers are unaware of the relay hop.

### Delivery Semantics

A successful `Send*` return does not mean the Helmsman or the underlying MistServer received the command. `SendLocal*` (e.g., `SendLocalDVRStop` at `api_balancing/internal/control/server.go:1878`) returns whatever `c.stream.Send(msg)` returns — gRPC accepted the message into its send buffer. The bytes may still be lost if the underlying connection dies before flush.

The HA forward layer (`CommandRelay.forward` at `server.go:728`) adds one more layer of confirmation: peer A returns `ForwardCommandResponse{Delivered: true}` (`api_balancing/internal/grpc/relay_server.go:106`) only if its `SendLocal*` dispatch succeeded. This still represents buffer-accept on the peer, not Mist confirmation.

Three patterns exist in the codebase for getting stronger guarantees. Each command-type should be classified into one of them.

#### Pattern 1 — Reverse-direction ack with `RequestId` correlation

The bidirectional control stream is already used for request/response on commands that return data. Helmsman issues the controller call, then sends a response message back through the same stream with the original `RequestId` (`pb.ControlMessage` payload variants). Foghorn waits on a per-`RequestId` channel.

Current users:

- `ValidateEdgeToken` — response sent by `sendEdgeTokenResponse` (`server.go:7477`)
- `EdgeMistAdminSession` — response sent by `sendEdgeMistAdminSessionResponse` (`server.go:7523`)
- `ThumbnailUpload` — response sent in `processThumbnailUploadRequest` (`server.go:7846`)

Most other commands carry a `RequestId` field (see `RelayRequestID` at `server.go:854`) but no response handler exists for them; the field is used only for logs.

#### Pattern 2 — Intent in Redis with atomic consume

Desired action is written to a Redis key with TTL. The instance that observes the completion event consumes it atomically. Any instance can write, any instance can consume; no in-process registry is involved.

Current users:

- Pending DVR stop: `{cluster_id}:pending_dvr_stop:{internal_name}` with TTL `pendingDVRStopTTL = 30 * time.Minute` (`api_balancing/internal/state/redis_store.go:18`); consumed via the `getAndDelete` Lua script (`redis_store.go:33-39`) when `StartDVR` arrives.
- Origin-pull arbitration: `{cluster_id}:origin_pull_lock:{stream_name}` via `SET NX EX` with the holder's `instanceID`; released via owner-checked Lua (`releaseLeaseScript`, `redis_store.go:49-55`).

#### Pattern 3 — Periodic reconcile loop

A loop on each instance re-derives desired state from authoritative storage and re-sends to current `conn_owner`. Transient failures heal on the next tick without per-command retry logic.

Current users:

- TLS certificate distribution: `StartCertRefreshLoop` (`server.go:6898`) re-issues `ConfigSeed` to every node every interval; a single drop is healed on the next tick.

#### Known Delivery Gaps

These are control commands where the current "fire once, return buffer-accept" semantic is the only convergence mechanism. They are tracked here as backlog; they are not addressed in code yet.

| Command                                         | Current semantic                                                                                | Why a single drop matters                                                                                              | Proposed pattern                                                                                                                                                           |
| ----------------------------------------------- | ----------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `CommandRelay.forward` stale-owner path         | Evict and return error (`evictStale` call sites in `CommandRelay.forward`, `server.go:760-797`) | During connection failover the new owner has already written its key; the caller never sees it                         | One re-`GetConnOwner` and retry after `evictStale()`                                                                                                                       |
| `SendStopSessions` (tenant kill)                | Per-node loop, log on error, continue                                                           | No observer event corresponds to "sessions stopped"; tenant keeps streaming through delinquency                        | Pattern 1: Helmsman acks with terminated count                                                                                                                             |
| `SendDVRStop` on a running stream               | One-shot send via relay (`SendDVRStop`, `server.go:1893-1910`)                                  | Disk continues filling until the publisher disconnects                                                                 | Pattern 2: write `{cluster_id}:dvr_stop_intent:{internal_name}:{dvr_hash}` with TTL; `RECORDING_END` handler does GETDEL; sweep retries unmatched intents older than grace |
| `ActivatePushTargets` / `DeactivatePushTargets` | One-shot send via relay                                                                         | Desired-state by nature; a drop leaves the node in the opposite state until the next user action triggers a fresh send | Pattern 3: per-node reconcile against the desired push-target set                                                                                                          |
| `ApplyManagedStream` / `RetractManagedStream`   | One-shot send via relay                                                                         | Same as above; desired-state managed-stream configs                                                                    | Pattern 3: per-node reconcile against the desired managed-stream set                                                                                                       |
| `ClipDelete` / `DvrDelete` / `VodDelete`        | One-shot send; populates `RequestId` that is never acked                                        | Orphan cleanup is the failure mode; eventually retried by cleanup loops                                                | Drop the unused `RequestId` for explicitness, or wire pattern 1 if cleanup confirmation becomes load-bearing                                                               |

Send-buffer race (`c.stream.Send` returns nil, TCP dies before flush) is only fully solved by an end-to-end ack — pattern 1 for commands that need it. For pattern-2 and pattern-3 commands the race is benign: the observer event or the next reconcile tick re-converges. gRPC keepalive eventually marks the dead stream so future sends to that node go through the relay path with a fresh `conn_owner`.

### Rehydration on Startup (consistent cut)

```
Foghorn instance starts
  → Connects to Redis
  → Capture changelog tail ID (XREVRANGE ... COUNT 1)     ← FIRST
  → SCAN {cluster_id}:streams:* → bulk load into in-memory map
  → SCAN {cluster_id}:nodes:* → bulk load into in-memory map
  → SCAN {cluster_id}:artifacts:* → bulk load into in-memory map
  → XREAD {cluster_id}:state_changelog from the captured tail  ← replay
  → Ready to serve (in-memory cache fully populated)
```

Capture-then-load makes snapshot + replay a **consistent cut**: a change appended before the capture is fully reflected in the write-through keys the SCAN loads; a change appended after it is replayed from the log. Nothing can fall between the snapshot and the live sync (the startup lost-update window the old pub/sub transport had).

Merge-not-replace: rehydration merges Redis data with any state already received from Helmsman heartbeats during startup, with identity fields merged ignore-empty. Score recomputation runs after deserialization.

### Ordering and replay semantics

The changelog (one Redis Stream per cache, `pkg/redis.Changelog`) replaces the earlier fire-and-forget pub/sub fanout, which delivered at-most-once with no ordering — a restarting instance silently missed changes forever, and two instances writing the same entity raced on arrival order. The previous mitigation compared cross-machine wall clocks, which broke under clock skew and after restarts.

With the log, ordering and replay come from the data structure itself:

- **Entry IDs are the versions.** Redis assigns each appended entry a monotonically increasing ID (`<ms>-<seq>`). Comparing two IDs orders the writes they carry with no reference to any wall clock, regardless of which instance produced them.
- **Per-entity watermarks.** Each instance tracks, per entity (`pkg/redis.Watermarks`), the highest entry ID it has published (its own writes) or applied (peer writes). The apply path skips any entry at or below the watermark — so a peer change that was logged before a later local write can never roll it back, and replayed entries apply idempotently.
- **Deletes are ordered like everything else.** A delete that reaches the apply path is by construction newer than anything local; a stale delete is dropped by the watermark. No wall-clock tombstone guards remain.
- **Self-originated entries** are skipped by `InstanceID` and only advance the watermark.
- **Bounded retention, gap-checked.** Streams are trimmed (`XADD MAXLEN ~ 100000`). A _restarting_ instance is always correct regardless of downtime: the write-through keys are the rehydration source and the consistent cut re-anchors replay at the current tail. A _live_ reader can fall behind retention (partitioned from Redis while peers keep appending); after any read failure the reader compares its cursor against the oldest retained entry and, on a gap, re-runs the consistent cut (capture tail → reload keys → resume) instead of silently skipping the trimmed range.

The registry's per-Location CRDT merge is unchanged: `Locations` is per-cluster state with one authoritative writer per cluster, so incoming snapshots still merge Location-by-Location (newest `UpdatedAt` wins, locally-known Locations preserved) — that is about merge meaning, not transport ordering.

Acceptance specs live in `api_balancing/internal/state/ha_ordering_spec_test.go` (stale snapshot / stale delete) and `api_balancing/internal/control/ha_ordering_spec_test.go` (clock-skewed delete / post-restart delete), plus the two-instance replay tests in `api_balancing/internal/state/changelog_sync_test.go`.

### Single-writer vs multi-writer state

Whole-struct snapshots over the changelog are only safe for **single-writer** state: each node's metrics, health, and stream instances funnel through that node's conn-owner instance, so the log totally orders one writer's snapshots. State writable from multiple instances must not ride them — last-snapshot-wins drops the other writer's contribution even with perfect ordering. Each multi-writer field gets one of three shapes:

> **Caveat — changelog IDs do NOT order across a conn-ownership handoff.** "Single-writer" holds only while one connection owns a node. During a reconnect/failover the owner changes, and a stale old-owner's snapshot can still be appended _after_ the new owner's — earning a higher entry ID and winning the watermark. Redis Stream IDs order by _append_ order, not report/ownership order. The **whole-node artifact inventory** therefore does not rely on the changelog watermark alone: it carries the connection **ownership fence** (issued monotonically at Register from a durable per-node Postgres counter) plus a per-connection sequence, and orders by `(fence, seq)` at **every** sink — in-memory acceptance gate, Postgres `node_artifact_report_watermark` CAS, the Redis key (a fenced `SetNodeArtifactsFenced` Lua CAS on a companion `artifacts_wm` watermark), and the changelog apply (gated by the `(fence, seq)` carried on every `NodeArtifactState` row, not the entry ID). Connection ownership itself is a **fenced `conn_owner` CAS**: `AcquireConnOwnerFenced` only takes the key when the caller's fence is strictly higher, a superseded registration is rejected (fail closed), and the losing connection is torn down when its `RefreshConnOwnerFenced` returns `ErrConnOwnerLost`. Redis being unreachable at acquire time also fails closed (the registration is rejected) so an unfenced owner never serves. A genuinely single-Foghorn cell runs without Redis (the fence is still enforced in memory + Postgres); multi-Foghorn without Redis remains unsupported (there is no shared ownership to fence).

During the v0.3 expand window, new per-key ordering counters allocate in the
`2^52` namespace while legacy global sequences remain in their existing low
namespace. The migration must never restart legacy sequences into the new range:
old-binary allocations must lose to every new-binary allocation on the same key.
Redis compares the large decimal integers numerically, but Go constructs the
persisted `fence-sequence` watermark string so Lua number formatting cannot round
or rewrite it in scientific notation.

- **Derived at read time** — the stream-union aggregates (`Viewers`, `TotalConnections`, `Inputs`, `BytesUp`, `BytesDown`). Per-(stream,node) instances are single-writer and replicate; the union is their sum, computed in the state getters (`deriveUnionStatsLocked`). The stored union fields still serialize (old-peer wire compat, each writer stores its own derived view) but are never served from an incoming snapshot.
- **Own keyed changelog entity** — `NodeState.OperationalMode` travels as `node_mode` entries with an independent watermark (`{cluster_id}:node_mode:{node_id}` write-through key). Incoming **node snapshots never overwrite a locally-known mode** (an in-flight heartbeat marshaled before a mode change would otherwise republish the old mode at a newer entry ID); first sight of an unknown node still adopts the snapshot's mode. `SetNodeOperationalMode` stays Postgres-first (`foghorn.node_maintenance`) and publishes both the dedicated entity and the node snapshot, so mixed-version peers converge during a rolling deploy; a mode set through an old-version instance reaches new instances via the 180s Postgres reconcile.
- **Shared bandwidth ledger** — `AddBandwidth` and ingress reservations are the per-direction sums from `node_reservation` changelog entries. Whole-node snapshots cannot overwrite them. Redis stores pending/held reservations under `{cell}:bw_resv:<node>` (expiry ZSET) and `{cell}:bw_resv_amt:<node>` (amounts and exact running totals); `{cell}:bw_resv_revision` supplies monotonic revisions across node eviction. Admission atomically includes observed load and every replica's reservations against the 85% usable budget. Events coalesce at 250 ms; connection owners sweep expiry every 10 seconds. Restart rehydrates the ledger before replay. A Redis outage uses each replica's memory mirror, so cross-replica overshoot is possible until Redis recovers; already-admitted fallback traffic is imported before accepting new work.
- **Local viewer correlation** — `PendingRedirects`, virtual viewer/session maps, `BinHost`, `EstBandwidthPerUser` and `LastPollTime` stay local. Activating a viewer changes its shared reservation from PENDING (30-second TTL) to HELD (120-second cap), without releasing it. A valid node report releases HELD traffic only when activation predates `received_at - measurement_window - 1 second`; older sidecars use a 10-second window. Invalid observations retain the last valid load. Node eviction and delete retries acquire the registration barrier before deleting the ledger, so another replica's reconnect wins.

The merge exceptions live in one place: `mergeIncomingNode` (`internal/state/cache.go`), used by both the changelog apply path and rehydration. Specs: `internal/state/union_viewers_test.go`, `internal/state/node_mode_sync_test.go`.

### Identity resolution facade

`api_balancing/internal/identity` is the runtime-placement and connected-mode
identity facade for "where does this stream/artifact live." Verified signed
media authority is the separate first-class front door for tenant/object
identity and business policy on media requests. A ready local projection
bypasses connected hydration; unready or never-seen authority may still use the
facade during rollout and connected operation. Non-media lifecycle, federation,
and management consumers also use the facade instead of hand-rolling cold-layer
lookup chains.

Resolution layers, in order, each filling blanks monotonically (never erasing earlier layers):

| Kind     | Chain                                                                                                                  |
| -------- | ---------------------------------------------------------------------------------------------------------------------- |
| stream   | in-memory state union (serving NodeID + its cluster) → stream registry → Commodore hydration on a connected fallback   |
| artifact | stream registry (cache → `foghorn.artifacts` / processing jobs SQL) → Commodore `Resolve*Hash` on a connected fallback |

Only an authoritative not-found (the system of record answered "does not exist", `identity.ErrNotFound` from the adapters) is negative-cached, briefly (30s), so an unknown name arriving with every Mist trigger can't become a Commodore RPC firehose. Transient failures — RPC errors, DB outages, context expiry — are never cached: a dependency flap must retry on the next trigger, not harden into a 30s hard unknown for freeze/mint/thumbnails. A registry with no Commodore client yet (boot window, reconnect) returns `control.ErrRegistryUnavailable`, which is transient by this rule. Per-layer consults are counted in `foghorn_identity_resolutions_total{kind,layer,outcome}` so the next siloing bug shows up on a dashboard.

For artifacts with no kind hint, the Commodore fallback probes clip→vod→dvr; per-kind authoritative misses are negative-cached in their own keyspace (shared by hinted and hintless calls), so partial knowledge survives a mixed round — a hash known to not be a clip skips that RPC while a transiently-failing vod probe is retried.

**Stale-on-transient-error (registry).** The registry's 30s TTL is a revalidation cadence, not an availability cliff: when re-hydration fails _transiently_ (Commodore RPC error, SQL outage, nil client), an expired entry is served as fallback while its age is within `ttl + staleMax` (default 5m, env `FOGHORN_REGISTRY_STALE_MAX`, 0 disables). Authoritative not-found always wins over a stale entry — a retracted stream must not be resurrected from cache. Runtime Locations stay fresh independently of Commodore (admission, federation ads, redis sync touch them), so stale-serving only defers identity refresh. Concurrent hydrations for the same reference share one RPC via singleflight, run on a context detached from the first caller's cancellation (`context.WithoutCancel` + 5s timeout) so an abandoned caller can't fail the round for every waiter. Outcomes are counted in `foghorn_stream_registry_resolutions_total{entity,outcome}` (`cache_hit`, `hydrated`, `stale_served`, `miss`, `unavailable`, `error`) with rate-limited warnings on stale serves.

**Media-plane resolve resilience — signed local authority.** The registry remains
the runtime location/placement facade, but tenant, object, ingest, source, and
playback policy authority now comes from the verified projection persisted in
the Foghorn cell database. `PLAY_REWRITE`, `/play`, gRPC
`ResolveViewerEndpoint`, and `USER_NEW` consume the same object+tenant version.
Artifact routing reuses that identity and local artifact/session state; optional
analytics or catalog metadata cannot trigger a second Commodore lookup. Ready
marked authority never falls back centrally on denial, corruption, or expiry.
Before a projection is marked ready, the old connected resolver is retained for
shadow comparison and mixed-version rollout.

The registry's stale window remains a compatibility/runtime-location aid; it is
not tenant or billing authority. Soft-expired signed authority remains usable
until its signed hard bound while a refresh is requested. Every logical
Commodore, Quartermaster, or Purser client invocation under a tagged media
request is counted by
`foghorn_media_request_central_rpcs_total{path,service,method}` so an undeclared
waterfall is visible and testable. Retries within that logical invocation are
intentionally not counted. Mist's literal legacy fallback
`"true"` is a value, not permission; explicit trigger actions remain the engine
boundary. See [Media-cluster authority](media-authority.md) and
[Mist trigger contract](mist-trigger-contract.md).

Commodore's pooled Foghorn clients keep breaker state per destination cell, and
`ApplyMediaAuthority` has an isolated breaker within that cell. A slow authority
store therefore cannot open the viewer/clip/DVR control breaker, and breaker
metrics identify the affected cell instead of collapsing every pool entry into
`name="foghorn"`.

Wiring lives in `cmd/foghorn/main.go` (`identity.SetDefault`); the facade itself imports no other internal package, with layers injected as narrow adapters — it works in every deployment shape, including registry-less tests and single-instance cells.

## Control Cells (VirtualFoghorn)

A **cell** is one Foghorn pool (the instances sharing a Redis, as described above). The control-cell model decouples "which clusters a cell serves" from "which cluster the cell physically runs in": every tenant-private / marketplace / self-hosted cluster is assigned a regional Foghorn control cell that owns Helmsman ConfigSeed distribution, tenant-alias TLS bundle delivery, and edge apply-state for it. Platform-official clusters control themselves (`control_cell_id = cell_id`). This is what lets a customer's self-hosted edge cluster run without its own Foghorn — a platform cell "virtually" controls it.

### Schema (quartermaster.infrastructure_clusters)

| Column                      | Meaning                                                                                                                                                     |
| --------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `control_cell_id`           | The Foghorn cell that controls this cluster. NULL until assignment runs; empty/self means the cluster controls itself (platform_official).                  |
| `eligible_serving_cell_ids` | Foghorn cells authorized to serve content from this cluster. Defaults to `[control_cell_id]`; intended to be populated when multi-cell serving is opted in. |
| `reassignment_state`        | NULL when no reassignment is open; `'switching'` while edges move; `'failed'` past the deadline. See Control-cell reassignment.                             |

### How assignments are populated (enforced today)

- **GitOps bootstrap**: the cluster manifest carries `cell` / `class` / `control_cell` / `eligible_serving_cells`, with render-time defaults in `cli/pkg/bootstrap/render.go` (Cell ← cluster ID, ControlCell ← Cell, EligibleServingCells ← [ControlCell]); Quartermaster's desired-state reconciler upserts them (`api_tenants/internal/bootstrap/clusters.go`).
  Media-authority seal recipients are derived from cells with an enabled Foghorn deployment plus
  explicitly declared `eligible_serving_cells`. An edge-only or storage-only cluster does not become
  a recipient merely from its cluster ID; every explicitly eligible cell must still map to an
  enabled Foghorn or production rendering fails.
- **Runtime creation**: `CreatePrivateCluster` / `EnableSelfHosting` (`api_tenants/internal/grpc/server.go`) pick a control cell by scoring healthy `platform_official` Foghorn instances (internal-control listener, running + healthy) on load and geo, then write `control_cell_id` = chosen cell, `eligible_serving_cell_ids` = `[control cell]`, and a `service_cluster_assignments` row for every running Foghorn of that cell, in the same transaction that creates the cluster row and owner access grant. Creation fails with `Unavailable` when the cell has no running Foghorn.
- **Private-cluster Foghorn rows**: Quartermaster's control-cell reconciler (`api_tenants/internal/grpc/private_cluster_control_cell.go`, every 30 s on each replica) keeps each `tenant_private` cluster assigned to the running Foghorns of its control cell. A row appears when a replica joins the cell and is removed when its instance stops or holds platform assignments only on another cell. `DrainServicePoolInstance` never deletes `tenant_private` rows, so `cluster provision` leaves private clusters served. Foghorn's served-cluster set, `GetClusterInternalFoghornGRPC`, and the cluster's Foghorn DNS records all read these rows, so losing one replica leaves its siblings serving the cluster. Foghorn reloads its served set every 5 minutes, and at once (at most every 5 s) when Quartermaster refuses an enrollment token because its cluster is missing from the set the Foghorn sent; it then retries the enrollment, so the first edge of a new private cluster enrolls on its first attempt.
- **Private-cluster initial readiness**: tenant-created clusters start with `health_status = unknown`. `ReportAliveNodes` changes an active private edge cluster to `healthy` when an active enrolled edge reports healthy media capability. The node's persisted cluster attribution determines which cluster changes. Capability writes, readiness and the owner's `cluster_updated` event commit together. Repeated healthy reports leave ready clusters alone; inactive nodes/clusters and explicit `degraded`, `offline`, `unhealthy` or `provisioning` states are preserved. This transition also repairs existing unknown clusters on their next healthy report. Publisher admission still checks node health, consent, entitlement and placement independently.

### What consumes the assignment (enforced today)

- **Navigator tenant-alias DNS membership**: the alias apply-state worker (`api_dns/internal/worker/tenant_alias_worker.go`) only publishes a cluster's edges into a tenant's DNS set when `ClusterControlCellHealthy` passes — resolved via Quartermaster `GetCluster` → `control_cell_id` → the _control cell's_ `health_status`. A degraded or offline controlling cell drops its controlled clusters out of the membership set until it recovers. Empty/self control cell falls back to the cluster's own health.
- **Public Foghorn addressing**: `lookupClusterPublicFoghornGRPC` falls back to the control cell's `base_url` when the controlled cluster has none, and a background repair batch copies the control cell's `base_url` onto `tenant_private` clusters missing one (`tenant_private_repair.go`).
- **Signed media authority**: Commodore copies `control_cell_id` and the normalized
  `eligible_serving_cell_ids` into each effective tenant grant. Their union is the delivery and
  sealed-secret recipient set. Foghorn retains the same fields in its durable signed projection;
  local routing may serve only from those delivered grants plus current cell-local reachability.
- The columns are exposed on the `InfrastructureCluster` proto (`ControlCellId`, `EligibleServingCellIds`) for any reader of `GetCluster`.

### Control-cell reassignment

`ReassignClusterControlCell` (service or platform-operator auth; CLI `frameworks admin clusters reassign-control-cell`) moves a tenant-private cluster to another active platform cell with a running Foghorn. An edge holds one control stream to one Foghorn, reached through the cluster's Foghorn address, so ownership moves first and the edges follow:

1. One transaction sets `previous_control_cell_id` to the old cell, `control_cell_id` and the matching `eligible_serving_cell_ids` entry to the target, and `reassignment_state = 'switching'` with a deadline. It also assigns the target cell's Foghorns, removes the previous cell's rows, and enqueues `cluster_updated`; Navigator's Foghorn DNS sync is woken after commit.
2. Each previous-cell Foghorn receives the cluster in `released_cluster_ids` at its next served-cluster refresh (every 5 minutes). It ends the local Helmsman streams of that cluster and refuses their registration. Helmsman redials the cluster's Foghorn address and reaches the new cell. The new cell's ConfigSeed versions order above the previous cell's because Foghorn floors its per-node counter to the applied version Helmsman reports at registration, so Navigator's seed-version fence also rejects late ACKs from the previous cell.
3. Foghorn's node-liveness publish (`ReportAliveNodes`) carries its `CLUSTER_ID` and each node's observation time. Quartermaster keeps the newest observation per node in `infrastructure_nodes.control_cell_id` and `control_cell_observed_at`.
4. The reconciler completes the reassignment once no node of the cluster observed in the last 3 minutes belongs to another cell. Past the deadline it marks the reassignment `failed` with the pending nodes. Both transitions are fenced on `reassignment_started_at`, and the state lives in the cluster row, so any Quartermaster replica resumes after a restart.

Edge updates do not cross a move. The new cell has none of the previous cell's saved edge updates and would start its own beside one that still runs, so `frameworks admin clusters reassign-control-cell` runs in this order:

1. `HoldClusterEdgeUpdates` sets `infrastructure_clusters.edge_update_hold_until` to 10 minutes from now.
2. The CLI asks the current cell's Foghorn for its done proof (`GetClusterUpdateCompletion`) over every edge it tracks or has a saved update for.
3. With no update open, `ReassignClusterControlCell` starts the move and clears the hold in the same statement. With an open update, an unreadable proof or a failed move, the CLI lifts the hold and refuses. A hold the CLI cannot lift, for example because it exited, ends by itself after 10 minutes.

`ListClusterReleaseTargets` sets `ClusterReleaseTarget.control_cell_switching` while `reassignment_state` is `switching` or the hold lasts. Foghorn skips such a cluster, and reads the cluster's target again right before it saves each start, so a hold that commits during a pass also stops that pass's starts; updates already sent still end. The one window left is between that read and the save of the start, a few database statements. Against a Foghorn before v0.3.18, which has no proof, the CLI warns and moves; against a Quartermaster before v0.3.18, which cannot hold, it warns and checks without the hold. Quartermaster does not check by itself.

A failed reassignment keeps control on the target while the previous cell keeps releasing edges; reassigning back to the previous cell is the rollback. `previous_control_cell_id` stays set after completion so that cell keeps refusing edges that reconnect through a stale address. `GetClusterControlCellReassignment` (CLI `frameworks admin clusters control-cell`) returns the state, deadline, error, and the edges still observed by another cell.

## Key Schema

### Local State (StreamStateManager)

| Key Pattern                                             | Value                                                                         | TTL                  |
| ------------------------------------------------------- | ----------------------------------------------------------------------------- | -------------------- |
| `{cluster_id}:streams:{stream_name}`                    | JSON: StreamState (node_id, tenant_id, status, tracks, viewers, buffer_state) | None (authoritative) |
| `{cluster_id}:stream_instances:{stream_name}:{node_id}` | JSON: StreamInstanceState (per-node stream data)                              | None                 |
| `{cluster_id}:nodes:{node_id}`                          | JSON: NodeState (base_url, geo, cpu, ram, bw, artifacts)                      | None                 |
| `{cluster_id}:artifacts:{node_id}`                      | JSON: list of artifacts stored on that node (written under the fenced CAS)    | None                 |
| `{cluster_id}:artifacts_wm:{node_id}`                   | String: `fence-seq` watermark gating the artifacts key write                  | None                 |
| `{cluster_id}:node_mode:{node_id}`                      | JSON: nodeModeRecord (mode, set_by, set_at) — multi-writer-safe mode record   | None                 |
| `{cluster_id}:conn_owner:{node_id}`                     | String: `instanceID\|grpcAddr\|fence` (fenced CAS ownership)                  | 60s                  |

### Federation Records (RemoteEdgeCache)

| Key Pattern                                                                                    | Value                                                                                          | TTL                                                                 |
| ---------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------- | ------------------------------------------------------------------- |
| `{cluster_id}:remote_replications:{stream_name}:{peer_cluster}`                                | JSON: ReplicationEvent (available, DTSC URL)                                                   | 5m                                                                  |
| `{cluster_id}:remote_live_streams:v3:records:{tenant_id}:{internal_name}:{origin_cluster}`     | Revision-fenced live/offline RemoteLiveStreamEntry for one origin                              | 30s live / 1h offline                                               |
| `{cluster_id}:remote_live_streams:v3:origins:{tenant_id}:{internal_name}`                      | Origin-cluster index for lifecycle lookup                                                      | 1h, refreshed by lifecycle events                                   |
| `{cluster_id}:remote_artifacts:{peer}:{artifact_hash}:{node}`                                  | JSON: RemoteArtifactEntry                                                                      | 90s                                                                 |
| `{cluster_id}:stream_peer_memberships:v2` (+ `_revisions:v2`, `_generations:v2`, `_states:v2`) | Redis hashes: per-stream peer membership, revision-fenced                                      | none while active; ended fences use DB-proven coordinated retention |
| `{cluster_id}:leader:{role}`                                                                   | String: instance_id                                                                            | 15s                                                                 |
| `{cluster_id}:peer_hints:v2:{contributor_id}`                                                  | JSON: one writer's replaceable peer-hint authority snapshot (address, lifecycle, tenant scope) | 30s                                                                 |

Peer-hint contributors are leased independently: tenant-validation discoveries and the active
leader's Quartermaster snapshot use separate keys. Imports aggregate only live v2 contributions,
so replacing or expiring one writer revokes its authority without another writer extending it. The
legacy `{cluster_id}:peer_addresses` raw-string hash is not read by v2 code and expires in place.

### Stream Registry (control.StreamRegistry)

Per-stream identity + per-peer Locations + admission state. Replaces the federation cache's per-stream entries (StreamAdRecord, PlaybackIndex, ActiveReplicationRecord — all deleted). Expiry is operational, not TTL-keyed: `SweepStaleLocations` runs every 30s and ages out Locations whose `UpdatedAt` is older than `maxAge` (default 5m), plus per-OutboundPull entries by their `CreatedAt`.

| Key Pattern                                    | Value                                                                                                              |
| ---------------------------------------------- | ------------------------------------------------------------------------------------------------------------------ |
| `{cluster_id}:registry:source:{internal_name}` | JSON: StreamEntry (TenantID, PlaybackID, IngestMode, RuntimeName, OriginClusterID, Locations→Location)             |
| `{cluster_id}:registry:artifact:{hash}`        | JSON: ArtifactEntry (Kind, InternalName, StreamID, TenantID, Status, RuntimeName, OriginClusterID, StorageCluster) |

#### The Locations map holds two namespaces

This is the single most misread structure in Foghorn. `Locations` is keyed by
**two different kinds of identifier at once**:

- The **local** slot is keyed by this Foghorn's `CLUSTER_ID` (`LocalLocationKey`).
- Each **federated** slot is keyed by the advertising peer's **control cell id**,
  never by that peer's `CLUSTER_ID`.

Neither key is a media cluster. Code scanning for peers must skip the local key
and must never compare a key against a cluster id — the placement readers do
exactly this two-key skip. A third namespace appears one level down:
`EdgeCandidate.ClusterID` is the edge's **virtual media cluster**, distinct from
both keys, and `OriginClusterID` on the entry is a media cluster the sender
reported, deliberately not defaulted to the location key because a guessed value
reads as a real origin claim downstream.

**No peer may write the local slot.** An advertisement naming it is refused twice
over: the server refuses a cell equal to this Foghorn's `CLUSTER_ID` or its
`MEDIA_AUTHORITY_CELL_ID`, and the registry independently refuses
`LocalLocationKey`. The reason is that `UpsertFederatedSource` replaces a location
wholesale rather than merging — a federated write there would drop the source
activity, owning node and pull bookkeeping the local slot carries — and an offline
advertisement withdraws it, which durably tombstones the entry for every replica
in the cell when it is the last location.

Location fields:

- **Federated (keyed by peer control cell)**: `IsOrigin`, `IsLiveNow`, `EdgeCandidates`, `AdTimestamp`
- **Local (keyed by this cluster's `CLUSTER_ID`)**: `IsOrigin`, `IsLiveNow`, `SourceNodes`, `SourceActive`, `SourceInactiveAt`, `OwnerNodeID` (admission), `ReplicatingFrom` + `PullDTSCURL` + `DestNodeID` + `DestNodeBaseURL` + `PullSourceNodeID` (dest-side pull), `OutboundPullers[]` (source-side pulls)

`SweepStaleLocations` (5-min maxAge) is a janitor, not the freshness gate. Serving
decisions gate federated edges on a **30s** `AdTimestamp` window, with two further
independent 30s clocks on `SourceObservedAt` and `DTSCObservedAt`; re-advertising
refreshes `AdTimestamp` but neither of the other two.

### Changelog Streams

- `{cluster_id}:state_changelog` — StreamStateManager `StateChange` entries (entity, operation, key, full payload). Entities: `node`, `stream`, `stream_instance`, `artifact`, `node_mode` (dedicated multi-writer-safe mode entity — see "Single-writer vs multi-writer state"). Receivers apply in log order, gated by per-entity watermarks; self-published entries are skipped by `instance_id`. Unknown entities are silent no-ops, which is what makes adding entities rolling-deploy-safe.
- `{cluster_id}:registry_changelog` — StreamRegistry `RegistryChange` entries, same semantics. Sources still merge per-Location on apply.

Both are normal persistent keys (trimmed with `MAXLEN ~ 100000`), so they survive Sentinel failover like the state keys do.

## docker-compose Topology

```yaml
# foghorn-redis: shared state backend for all Foghorn instances
foghorn-redis:
  image: valkey/valkey:8.1-alpine
  command: valkey-server --appendonly yes

# foghorn (instance 1): FOGHORN_INSTANCE_ID=foghorn-1
foghorn:
  environment:
    CLUSTER_ID: ${CLUSTER_ID}
    REDIS_URL: redis://foghorn-redis:6379
    FOGHORN_INSTANCE_ID: foghorn-1
    FOGHORN_INTERNAL_GRPC_BIND_ADDR: 0.0.0.0:18019
    FOGHORN_EXTERNAL_GRPC_BIND_ADDR: 0.0.0.0:18029
    FOGHORN_RELAY_ADVERTISE_ADDR: foghorn:18019
    NODE_ID: regional-1 # used by BootstrapService for service registration
  ports: [18008, 18019, 18029]

# foghorn-2 (instance 2): FOGHORN_INSTANCE_ID=foghorn-2
foghorn-2:
  environment:
    CLUSTER_ID: ${CLUSTER_ID}
    REDIS_URL: redis://foghorn-redis:6379
    FOGHORN_INSTANCE_ID: foghorn-2
    FOGHORN_INTERNAL_HTTP_PORT: 18027
    FOGHORN_INTERNAL_GRPC_BIND_ADDR: 0.0.0.0:18019
    FOGHORN_EXTERNAL_GRPC_BIND_ADDR: 0.0.0.0:18029
    FOGHORN_RELAY_ADVERTISE_ADDR: foghorn-2:18019
    NODE_ID: regional-2
  ports: [18018, "18039:18029"]
```

Both instances register independently with Quartermaster via `BootstrapService`
using the internal gRPC port for service-to-service discovery. Registration gets
one bounded startup attempt; an unavailable Quartermaster is reconciled in the
background and does not delay the local gRPC or HTTP listeners. Likewise,
served-cluster refresh and Commodore authority replay run as repair work after
local state is available. HA relay addressing is not taken from Quartermaster;
it is the internal `FOGHORN_RELAY_ADVERTISE_ADDR` value stored in Redis
connection ownership. An upstream load balancer (Nginx, Caddy, or cloud LB)
distributes public HTTP and public edge-control requests across instances.

### Local HA Relay Validation Matrix

Use this matrix when validating relay behavior locally with `docker-compose`.

| Scenario                              | Setup                                                                            | Expected result                                                                              |
| ------------------------------------- | -------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------- |
| Local ownership                       | Helmsman stream connected to same Foghorn instance handling RPC                  | Command is delivered via `SendLocal*`; no relay hop                                          |
| Mixed ownership (same cluster)        | RPC lands on `foghorn-1`, node stream owned by `foghorn-2` in Redis `conn_owner` | `foghorn-1` relays via `ForwardCommand`; `foghorn-2` delivers locally                        |
| Stale ownership drift                 | Local stream exists but `stream.Send` fails (transport error)                    | Command returns local error and **must not relay**                                           |
| Cross-cluster remote artifact command | Remote peer receives command for artifact it does not own                        | Peer returns `handled=false`; caller continues trying other peers                            |
| Cross-cluster mixed ownership         | Remote command lands on non-owner Foghorn instance in destination cluster        | Destination cluster uses intra-cluster relay and returns `handled=true` to federation caller |

Deterministic automated coverage:

- `api_balancing/internal/control`
  - `TestSendWithRelay_LocalSuccess`
  - `TestSendWithRelay_LocalFailRelay`
  - `TestSendWithRelay_LocalSendErrorDoesNotRelay`
- `api_balancing/internal/grpc`
  - `TestForwardCommand_AllCommandTypes`
  - `TestForwardCommand_NodeNotConnected`
- `api_balancing/internal/grpc`
  - `TestForwardArtifact_NoPeerHandles`
  - `TestForwardArtifact_PeerError_ContinuesToNext`

Manual smoke check with compose topology:

1. `docker compose up -d foghorn foghorn-2 foghorn-redis`
2. Ensure both relay endpoints are healthy: `curl -sf http://localhost:18008/health` and `curl -sf http://localhost:18028/health`
3. Verify ownership keys use distinct instance IDs:
   - `redis-cli GET '{<cluster_id>}:conn_owner:<node_id>'`
   - Expect `foghorn-1|...` or `foghorn-2|...`, never blank instance IDs.

## Key Files

- `api_balancing/internal/state` - StreamStateManager: in-memory state + Redis write-through
- `api_balancing/cmd/foghorn` - Wiring: Redis connection, CLUSTER_ID, FOGHORN_INSTANCE_ID
- `api_balancing/internal/control` - CommandRelay, Send*/SendLocal* wrappers, connection lifecycle hooks
- `api_balancing/internal/grpc` - FoghornRelay gRPC handler (dispatches to SendLocal\*)
- `api_balancing/internal/federation` - RemoteEdgeCache: federation telemetry cache + leader lease
- `api_balancing/internal/control` - StreamRegistry: per-stream identity + per-peer Locations + admission/replication state, with Redis backing (RedisRegistryStore) and cross-instance changelog replay
- `api_balancing/internal/identity` - identity resolver facade (state → registry → Commodore), wired in `cmd/foghorn/main.go`
- `pkg/redis/changelog.go` - Changelog (Redis Stream append/tail/read) + Watermarks (per-key ordering)
- `pkg/proto` - FoghornRelay service definition
- dev compose configuration - foghorn + foghorn-2 + foghorn-redis topology

## Redis Topology

Foghorn's Redis client uses `go-redis/v9` `UniversalClient`, which supports three deployment topologies selected at runtime via environment variables. All key patterns use `{cluster_id}:` hash tags, ensuring Lua scripts and multi-key operations (SCAN + MGET) remain slot-safe across all topologies.

### Single Node (development default)

```
REDIS_URL=redis://foghorn-redis:6379
```

No `REDIS_MODE` set — falls back to `NewClientFromURL`. This is the docker-compose default.

### Sentinel (production recommended)

```
REDIS_MODE=sentinel
REDIS_ADDRS=sentinel-1:26379,sentinel-2:26379,sentinel-3:26379
REDIS_MASTER_NAME=foghorn-master
REDIS_USERNAME=foghorn-cluster-abc    # optional, Redis ACL
REDIS_PASSWORD=secret                 # optional
```

Eliminates Redis as a single point of failure. Automatic failover in ~15-30s.

The manifest's `host` / `replica_hosts` are the initial topology only. Once
running, Sentinel owns which server is primary. Provisioning (the
`frameworks.infra.redis` role) renders declared settings to
`/etc/frameworks/redis/<instance>.conf`, and each process runs from a
runtime-owned file in its data dir (`runtime.conf` for servers, which
`include`s the declared file; `sentinel.conf` for Sentinel). Sentinel's
`CONFIG REWRITE` persists role changes there, so a restarted server comes back
in its current role. A provisioning re-run rewrites the runtime file only when
the declared settings change, and then carries over the live role (from the
running process, else the last persisted state), so it never demotes the
current primary or points Sentinel back at the original one. Every server
carries `masterauth`, because any of them can be demoted to a replica.
Servers and Sentinels log to journald (`logfile ""`), whose size cap bounds
a replica stuck in a reconnect loop; the role removes any log file left under
`/var/log/frameworks/redis`.

`frameworks cluster release apply` converges these hosts before it upgrades
services, so a role change reaches running clusters without
`cluster provision --force`. It reads the live primary from the servers,
converges the other servers one at a time and waits for each to sync, then
each Sentinel with a `SENTINEL CKQUORUM` check, and converges the live primary
last. When the primary's config changed, a `SENTINEL FAILOVER` first moves the
primary role to a synced replica, so the restart hits a replica. See
`cli/cmd/cluster_release_redis_convergence.go`.

```
          sentinel-1    sentinel-2    sentinel-3
              │              │              │
              └──────┬───────┘──────┬───────┘
                     │              │
               ┌─────┴─────┐ ┌─────┴─────┐
               │   Master   │ │  Replica   │
               │ (writes)   │ │ (standby)  │
               └────────────┘ └────────────┘
                     │              │
              ┌──────┴──────┬───────┴──────┐
              │ Foghorn 1   │  Foghorn 2   │
              │ (leader)    │  (replica)   │
              └─────────────┘──────────────┘
```

### Cluster (future: co-located multi-cluster at scale)

```
REDIS_MODE=cluster
REDIS_ADDRS=node-1:6379,node-2:6379,node-3:6379
REDIS_USERNAME=foghorn-cluster-abc
REDIS_PASSWORD=secret
```

For operators running many foghorn clusters in the same region on a shared Redis Cluster. Each cluster's data lands on one shard (via `{cluster_id}:` hash tags). Per-shard replicas provide HA. Use Redis ACLs to isolate clusters: `ACL SETUSER foghorn-abc on >pass ~{abc}:* &foghorn:{abc}:* +@all`.

Redis Cluster is designed for single-region deployments (<10ms inter-node latency). Cross-region state distribution is handled by the federation gRPC layer, not Redis topology.

## Gotchas

- **No short TTL on authoritative state**: Stream and node state in Redis has no TTL. Convergence is handled by heartbeat freshness and explicit lifecycle updates (stream offline, node disconnect). Federation state has TTLs because it originates from remote clusters.
- **FOGHORN_INSTANCE_ID is required per instance**: Used for leader election. If two instances share the same ID, leader lease contention will cause PeerChannel flapping.
- **Marshal-under-lock**: State mutations hold the write lock through JSON marshaling and Redis SET to prevent concurrent reads from seeing partial state.
- **Merge-not-replace rehydration**: On startup, Redis data is merged with any state already received from Helmsman heartbeats. This prevents a slow Redis SCAN from overwriting fresher data.
- **Score recomputation after deserialization**: Rehydrated NodeState objects need their composite scores recomputed (scores aren't persisted; they're derived from CPU/RAM/BW/GEO).

## Atomic publisher admission

[Publisher admission](publisher-admission.md) specifies the signed snapshot,
separate global lease, and ordered database preparation/confirmation protocol.
Source projection remains outside SQL and confirmation rechecks the exact
unended generation. Durable recovery handles unknown replies and forwards edge
abandonment even when no session was committed in this cell. All close, reaper,
node-loss and takeover paths retain the same stream/generation fences.
