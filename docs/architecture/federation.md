# Foghorn Federation - Cross-Cluster Stream Delivery

Direct Foghorn-to-Foghorn gRPC protocol for cross-cluster stream replication, artifact access, and real-time telemetry exchange. Enables viewers to be served from the best edge regardless of which cluster hosts the stream.

## Architecture

```
Cluster A (tenant's preferred)              Cluster B (origin)
┌─────────────────────────┐                ┌─────────────────────────┐
│ Foghorn A (leader)      │                │ Foghorn B (leader)      │
│  ├─ PeerManager ────────│── PeerChannel ─│── FederationServer      │
│  ├─ FederationClient    │── QueryStream ─│── LoadBalancer (score)  │
│  ├─ FederationServer    │── NotifyOrigin │── ActiveReplication     │
│  └─ RemoteEdgeCache ◄───│── Advertisements│── PrepareArtifact       │
│         │(Redis)         │                │         │(Redis)        │
│  Foghorn A (replica)    │                │  Foghorn B (replica)    │
│  └─ reads RemoteEdgeCache                │  └─ reads shared state  │
│                         │                │                         │
│  Helmsman A1 ── Edge A1 │                │  Helmsman B1 ── Edge B1 │
│  Helmsman A2 ── Edge A2 │                │  Helmsman B2 ── Edge B2 │
└─────────────────────────┘                └─────────────────────────┘
         ↕ (DTSC replication between MistServer instances)
```

## Service Responsibilities

| Component        | Role                                                                                                                                                                                                                                                                                                                                                              | Data                                                                                                                                                                                                                                                                       |
| ---------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| FederationServer | Handles inbound gRPC RPCs (QueryStream, NotifyOriginPull, PrepareArtifact, PeerChannel, QueryPlacementCandidates, PreparePlacement, CreateRemoteClip, CreateRemoteDVR, ListTenantArtifacts, MigrateArtifactMetadata, ForwardArtifactCommand, MintStorageURLs, DeleteStorageObjects)                                                                               | Reads local LoadBalancer scores; records outbound pulls on StreamRegistry Location[local].OutboundPullers (NotifyOriginPull); files peer advertisements into the StreamRegistry and replication events into RemoteEdgeCache                                                |
| FederationClient | Pool wrapper for outbound unary RPCs to peer Foghorns                                                                                                                                                                                                                                                                                                             | Uses FoghornPool lazy connections                                                                                                                                                                                                                                          |
| PeerManager      | Manages PeerChannel lifecycles, peer discovery, advertisement push, leader election                                                                                                                                                                                                                                                                               | Redis leader lease, peer address map                                                                                                                                                                                                                                       |
| StreamRegistry   | Unified per-stream identity + replication + admission state (control package). Federated peer ads upsert here as `Locations[peer_control_cell]` (see the two-namespace note in foghorn-ha.md); local in-flight pulls land as `Locations[local].ReplicatingFrom + PullDTSCURL + DestNodeID`; source-side outbound pulls land as `Locations[local].OutboundPullers` | Redis backing (`{cluster_id}:registry:source:*`, `{cluster_id}:registry:artifact:*`) with cross-instance changelog replay (ordered Redis Stream; see foghorn-ha.md); SweepStaleLocations (30s tick / 5-min maxAge) ages stale federated entries + per-OutboundPull entries |
| RemoteEdgeCache  | Cross-cluster replication, live-stream and artifact records, plus source-revision-fenced stream peer membership (Redis). Stream identity / playback index / active replication live in StreamRegistry.                                                                                                                                                            | remote_replications (5m), remote_live_streams v3 per origin (30s live / 1h offline), remote_artifacts (90s), stream_peer_memberships (non-expiring active records; ended fences use DB-proven coordinated retention)                                                       |
| Quartermaster    | Peer discovery via `ListPeers(cluster_id)`                                                                                                                                                                                                                                                                                                                        | Returns peer cluster addresses and shared tenant lists                                                                                                                                                                                                                     |

## Data Flows

### Cross-Cluster Viewer Routing

```
Viewer → Foghorn A (tenant's cluster)

Two distinct paths reach a peer, and they discover it differently.

**Placement (live routing).** Peers push StreamAdvertisements every 5s, and the
StreamRegistry files each as a federated `Location` keyed by the sending control
cell. That directory is what the placement readers consult; each federated edge is
gated on advertisement freshness, so a cell that stops advertising disappears
rather than going stale. See [media placement](media-placement-policy.md).
Only a cell's PeerManager leader advertises. When the leader dies, a standby
replica takes its 15s lease within a second of expiry and advertises on each
PeerChannel as soon as it connects, without waiting for the 5s push. A peer's
30s window starts at the edge report an advertisement carries, which is up to
one 10s report interval old when sent, so the handoff has to fit in what is left.
Frames for a peer that reads slowly wait as one newest version per stream and kind,
so no stream's refresh displaces another stream's advertisement. The end of a stream
that could not be sent is kept for the next connection.

**Legacy `/source` (Mist source resolution).** This path does not read the
federated directory at all. It resolves `origin_cluster_id` for the stream — from
the trigger stream-context cache, signed local authority, or Commodore — then:

1. Refuse if the origin is this cluster, or absent
2. Reauthorize: the origin must be in the tenant's current `cluster_peers`,
   resolved fresh so a revoked peer cannot ride stale cached origin state
3. One directed `QueryStream` to that cluster, which returns scored
   EdgeCandidates with DTSC URLs. There is no fan-out and no cross-cluster
   scoring comparison
4. `NotifyOriginPull` → `MarkReplicating` locally + `RecordOutboundPull` on the
   peer → hand Helmsman the DTSC source

Viewers are never redirected to another cluster's play endpoint. Cross-cluster
serving is always an origin pull into a local edge, so the viewer keeps talking to
the cluster it resolved.
```

### PeerChannel Exchange

PeerChannel is declared bidirectional but used in one direction: the dialing side
sends, the receiving side never does. Four payload types are live:

| Message               | Interval               | Purpose                                                                                                               |
| --------------------- | ---------------------- | --------------------------------------------------------------------------------------------------------------------- |
| StreamAdvertisement   | 5s                     | Push-based stream directory with per-edge scoring; builds Adj-RIB-In, eliminates Commodore dependency in steady state |
| StreamLifecycleEvent  | On change + 5s refresh | Stream live/offline (cross-cluster ingest dedup)                                                                      |
| ReplicationEvent      | On change              | Origin-pull started/stopped (prevents pull loops)                                                                     |
| ArtifactAdvertisement | 30s                    | Hot artifact locations on peer edges (avoids S3 round-trips)                                                          |

The remaining four arms — `EdgeTelemetry`, `ClusterEdgeSummary`, `PeerHeartbeat`
and `CapacitySummary` — have no sender and no handler. They fed the retired
remote-edge scoring path; the receiver consumes them without storing them so a
peer on older code is not answered with an unknown-payload warning. Peer liveness
is the gRPC keepalive on the connection, not a heartbeat frame.

#### `control_cell_id` is required on advertisements

`StreamAdvertisement.control_cell_id` names the sender's control cell, and it is
the key the receiving registry files the resulting federated `Location` under. It
is **required**: an advertisement without it is dropped, with a warning throttled
to once per peer per minute. There is no fallback to the sender's `CLUSTER_ID`,
because every consumer of that key compares it against a control cell — a location
filed under a cluster id would match nothing and the cell would silently refuse to
serve rather than degrade visibly.

`ReplicationEvent` carries the same field, alongside `cluster_id`, which is the
**media** cluster the replica lands in. Loop prevention compares a request's remote
against all three recorded identities (control cell, media cluster, and the
PeerChannel identity the frame arrived under) because callers name the remote in
different namespaces: placement and DVR name a cell, the legacy `/source` path
names the origin media cluster it got from Commodore.

#### Peer identity is bound to the channel's certificate

`cluster_id` on the first frame is a claim; the channel's TLS client certificate
proves it. Foghorn's internal listener requests (does not require) a client
certificate, and the federation pool presents the node's internal-CA leaf from
`GRPC_TLS_CERT_PATH`/`GRPC_TLS_KEY_PATH`. Navigator issues every internal leaf
with a URI SAN `spiffe://frameworks.internal/node/<node_id>/service/<service>`
and the client-auth EKU, and reissues a stored leaf that lacks it, so Privateer's
next sync gives every node one. On PeerChannel the receiver:

1. verifies the chain against the internal CA alone (`GRPC_TLS_CA_PATH`, no
   system roots) with the client-auth EKU, and requires service `foghorn`;
2. asks Quartermaster which media clusters the node serves — the running
   `foghorn` instances on that node and their `service_cluster_assignments`
   (the instance itself is registered under the host's infrastructure cluster,
   so the SAN's cluster is never the cell identity) — cached for a minute and
   served up to a day stale while Quartermaster is unreachable;
3. refuses the channel (`PermissionDenied`) unless the claimed `cluster_id` is
   one of them. A peer without a service identity receives `Unauthenticated`.

Starting with `v0.3.19`, each peer must present its Navigator-issued Foghorn
service identity. The `v0.3.18` rollout allowed old peers to connect while
Privateer refreshed their certificates. Foghorn refuses to start with
`FEDERATION_ENABLED=true` unless `GRPC_TLS_CA_PATH`, `GRPC_TLS_CERT_PATH` and
`GRPC_TLS_KEY_PATH` are all set; `GRPC_ALLOW_INSECURE` does not change that,
and a pool with the CA verifies peers and presents the leaf under it. The
compose environments federate the same way, on the leaves `internal-pki`
issues (see the internal CA section of `tls.md`).

The unary federation RPCs go through the same check
(`authenticatePeerCaller`) before their handler acts, with the cluster the
request claims for its caller in place of the first frame's `cluster_id`:
`requesting_cluster` on `QueryStream`, `PrepareArtifact`, `CreateRemoteClip`,
`CreateRemoteDVR`, `ListTenantArtifacts`, `MintStorageURLs` and
`DeleteStorageObjects`, and `dest_cluster_id` on `NotifyOriginPull`. The
claimed cluster may be one of the media clusters the caller's Foghorn serves,
not only its `CLUSTER_ID`, which the Quartermaster assignments above cover.
Refusals carry the same codes as on PeerChannel. `QueryPlacementCandidates`,
`PreparePlacement`, `MigrateArtifactMetadata` and `ForwardArtifactCommand` name
no caller cluster (their cluster ids name the cells or clusters the call is
about), so only a presented identity is checked there: one that does not verify
is refused, and a call without one is admitted. An empty claim is treated the
same way. The method-to-field table is `federationUnaryCallerClaims`; a test
walks the service descriptor and fails for a unary method missing from it, and
a method missing at runtime is refused (`Internal`).

Each PeerChannel handler then binds what it stores to the channel, not the payload's claim:

- a lifecycle event must name the channel's cluster, and the channel's cluster
  must be a known peer (Quartermaster or Commodore peer records) before any
  tenant check, so an unknown cluster cannot mark a tenant's stream live
  elsewhere and refuse its publisher;
- a replication event is cached only from a known peer, naming only that
  peer's own control cell and its own media cluster or one Quartermaster places
  in its cell (never this cell's own or served clusters), for a stream this cell
  knows, of a tenant the peer is not known to exclude;
- a stream advertisement may not name this Foghorn's own identity (checked in
  both namespaces: `CLUSTER_ID` and `MEDIA_AUTHORITY_CELL_ID`), a cell other than
  the one the peer is known to belong to, or a second cell mid-channel — the first
  cell a channel names is pinned for its lifetime. A peer with no known cell may
  name only its own cluster id as its cell.

Advertised lease epochs above 2^40 are refused (Commodore mints them from 1 per
stream), and an epoch or source revision more than 2^32 past the held view is
refused as not drawn from the counter; a held view that far ahead of the owner's
yields to it, which heals a record poisoned by a forged value. A legacy
(epoch-0, outage-admitted) withdrawal older than the held legacy owner's
revision is stale and does not erase it.

Lifecycle frames carry the publisher source revision. A cell's global PostgreSQL source-revision
allocator is a PostgreSQL sequence shared by old and new replicas. The v0.3 expand migration locks
and advances it above every durable session and effect revision (and the compatibility clock used by
pre-release builds), so rolling Foghorns cannot issue the same token. Repair that must jump above an
external watermark releases its read-phase stream lock, briefly locks and advances the sequence in a
standalone transaction, then reacquires and revalidates the stream before the Redis CAS. Neither slow
Redis I/O nor a stream-lock waiter can overlap the allocator lock, and an unused token after failed
revalidation is an intentional harmless gap. A per-stream repair can never rewind another
stream's ordering fence. Receivers keep a separate Redis record for
each origin cluster and apply the revision CAS only within that origin: lower same-origin revisions
are ignored, and offline wins an equal-revision tie. Per-cell PostgreSQL sequences are not compared
across origins. Lookup returns any origin whose live record remains current. This ordering applies
across PeerChannel reconnects, not only within one gRPC stream; periodic live heartbeats reuse the
active tracked generation's revision. Outbound channels bind lifecycle payloads to the configured
peer cluster. Inbound channels take the first frame's cluster, bound to the channel's certificate
as above, and require every later frame and lifecycle payload to repeat it.

### Peer Discovery

1. **Demand-driven** (fast): Stream validation returns `cluster_peers[]` from Quartermaster. The admission-effects obligation persists their complete hints; its leader-owned `TrackStream` step CAS-replaces the generation's complete membership (including an empty set) by `source_revision` and opens required PeerChannel connections before lifecycle broadcast can complete. Ended revisions remain as fences until PostgreSQL proves no pending admission callback can issue an older write. Publisher source revision is not topology authority: conflicting active addresses fail closed unless the current leased Quartermaster snapshot resolves them.
2. **Reconciliation** (5-min polling plus the `WatchPeers` stream): PeerManager.refreshPeers calls `Quartermaster.ListPeers(cluster_id)` to catch topology changes, in one attempt bounded to 5 s so the leader's lease renewal never waits on Quartermaster. Quartermaster's last answer is the leader's peer set until it answers again: it is kept in Redis without expiry (`{cluster}:peer_quartermaster_snapshot:v1`), a new leader starts its term from it, and an unreachable Quartermaster freezes the set rather than emptying it. A peer leaves the set only when Quartermaster answers without it. An account in `foghorn.tenant_erasures` is left out of the answer, because Quartermaster names it until its own records are erased; a peer that shares only such accounts is left out too. Quartermaster returns only healthy Foghorn addresses, so while every Foghorn of a peer cluster restarts it names the cluster (still sharing tenants) with no address; the leader keeps that cluster's last known addresses, in memory and in the stored answer that standbys and the next leader read, and keeps redialing them.
3. Federation address convention: `TenantClusterPeer.foghorn_grpc_addr` is the internal Foghorn listener for the peer cluster, normally a mesh address on `:18019` with `foghorn.internal` TLS identity. The durable admission hint and `TrackStream` consume that Quartermaster-provided address. Missing peer addresses are a control-plane discovery problem; federation must not silently fall back to the public edge-bootstrap listener.

### Peer Lifecycle Types

| Type          | When                              | Example                                                                                         |
| ------------- | --------------------------------- | ----------------------------------------------------------------------------------------------- |
| Always-on     | Official ↔ preferred cluster pair | PeerChannel held open regardless of stream activity; carries stream and artifact advertisements |
| Stream-scoped | Other subscribed clusters         | PeerChannel opens on first stream, closes when last stream ends (UntrackStream)                 |

### Cross-Cluster Artifact Access

Cross-cluster artifact access is a read-through model: no bulk replication, no
copy jobs. The requesting cluster resolves a durable or hot source at the
origin, records a local pointer row, and its Helmsman relay/block cache reads
bytes on demand. Four pieces cooperate:

| Piece                                                        | Where                                                                                              | Role                                                                                                                                                                                                  |
| ------------------------------------------------------------ | -------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `PrepareArtifact` (federation RPC)                           | `api_balancing/internal/federation/server.go`                                                      | Origin-side decision: presigned S3 GET, peer-relay grant, storage redirect, or not-ready                                                                                                              |
| resolve→authorize→adopt front doors                          | `api_balancing/internal/control/cross_cluster_artifact.go`, `playback.go`, `triggers/processor.go` | Requesting-side allowlist enforcement + local pointer-row adoption (`/play` and direct-edge STREAM_SOURCE)                                                                                            |
| `RelayResolve` (Helmsman ⇄ Foghorn)                          | `api_balancing/internal/control/relay_resolve.go`                                                  | Byte-serve-time resolution for Helmsman's `/internal/artifact/*` relay: presigned URLs + sidecars + size from the adopted row                                                                         |
| `MintStorageURLs` / `DeleteStorageObjects` (federation RPCs) | `federation/server.go`                                                                             | Delegated **write** against a storage cluster the caller cannot mint for locally. The whole inbound surface is gated by `FEDERATION_ENABLED` and restricted to provider-operated Foghorns — see below |

#### Storage ownership gate: canLocallyMintFor

One rule decides "can this Foghorn pool sign S3 URLs for that cluster":
the target cluster must be **served locally** (`isServedCluster`) AND the
local S3 client's backing tuple (bucket + endpoint + region + prefix,
full-tuple equality — bucket name alone collides across MinIO/R2/Bunny, and
two clusters can share one bucket/endpoint/region but write under different
prefixes, so prefix is load-bearing) must match the cluster's **advertised
backing**. A served cluster that advertises no dedicated bucket uses the
pool's own S3. A bucket without an adopted prefix is an incomplete descriptor
and counts as no dedicated bucket.

The advertised backing is a per-cluster fact. Quartermaster publishes each
cluster's adopted S3 descriptor in the cell's placement membership
(`PlacementMembershipCluster.storage_backing`, part of the membership
revision and fingerprint), and Foghorn reads it from the snapshot it holds
and stores, so the gate makes no Quartermaster call beneath a viewer request,
including a peer's `PrepareArtifact` for cross-cluster stored playback. A
cluster the snapshot does not list has an unknown backing: the gate refuses
it, and the storage resolver answers unavailable when this pool serves it and
federation when another pool does. Only while Foghorn has never received or
loaded a snapshot carrying backings (no snapshot yet, a Quartermaster without
membership, or one that predates `storage_backing`) does it read the
tenant's `GetClusterRouting` `cluster_peers` instead, cached for 60 s (5 s
after a failure); a failed read or a cluster outside the tenant's peers then
counts as no dedicated bucket.

The same rule is used symmetrically:

- `PrepareArtifact` emits `RedirectClusterId` when the artifact's
  authoritative cluster (`COALESCE(storage_cluster_id, origin_cluster_id)`)
  fails the gate — read redirect.
- `MintStorageURLs` rejects with `storage_not_owned_here` when the caller
  claims a target this pool doesn't own — write validation.

Sharing the rule prevents the asymmetry where a pool would redirect a read
but accept a write to the same cluster.

#### PrepareArtifact decision tree (origin side)

```
Viewer requests clip/VOD on Cluster A, artifact lives on Cluster B:

1. Foghorn A: PrepareArtifact(artifact_hash, tenant_id) → Foghorn B
2. Foghorn B: queries foghorn.artifacts (tenant-scoped, status != 'deleted')
3. If the row's authoritative cluster is one B can't mint for
   (canLocallyMintFor fails): returns RedirectClusterId → A re-issues
   PrepareArtifact to that storage cluster (single hop; chained redirects
   are rejected, and the redirect target is allowlist-authorized BEFORE
   the dial).
4. If sync_status='synced': mints presigned S3 GET URL (15min) → returns to A,
   which hands its relays a resolve TTL ending one minute before the expiry
   signed into that URL
5. Else if storage_location is local/freezing and a local origin node has
   the canonical full file on disk (foghorn.artifact_nodes row with
   role='origin', is_complete=true, not orphaned, last_seen < 90s) and its
   registered cluster may serve the artifact's tenant:
   Foghorn B mints a short-lived opaque
   capability grant (5min TTL, stored in B's Redis, bound to {origin node
   id, artifact_hash, allowed media + .dtsh paths}) and returns
   peer_relay_url + peer_relay_grant_id → A. Cluster A's Helmsman block
   cache fetches blocks directly from origin node's Helmsman with the
   grant id as Authorization: Bearer. No S3 sync wait. The peer URL's
   host is the origin node's per-node edge FQDN
   (`edge-<node>.<cluster>.<root>`, the `Site.EdgeDomain` of its persisted
   ConfigSeed): Caddy routes `/internal/artifact/*` to Helmsman only on that
   host, while the advertised `base_url` names the `EDGE_PUBLIC_URL`
   playback host that Caddy hands to Mist. A node whose seed carries no edge
   domain has no Caddy relay route and is addressed at its `base_url`
   origin.
6. Else: returns Ready=false; Foghorn A surfaces 503 to the viewer.
   The freeze pipeline lands the bytes asynchronously; the next viewer
   attempt picks up where the failed one left off.

For clip/VOD: returns a single URL — either S3-presigned or peer-relay —
plus format, stream_internal_name, and size (the block cache needs size
up-front to plan range splits).
```

The peer-relay grant is an opaque random id, not a self-validating token:
the serving edge holds no signing key. When the origin node's Helmsman
receives the pull, it asks its own Foghorn (AuthorizeRelayPull over the
control stream) to confirm the grant against the artifact, serving node,
and exact request path that Foghorn minted. The requesting cluster treats
the id as opaque and forwards it through to its local block cache. This
keeps trust boundaries intact (no key on edges, no cross-cluster key
distribution; a grant's access ends when its short TTL expires, with no explicit revoke) while letting
hot-but-unsynced artifacts serve viewers immediately across the federation.

The origin's answer also names the cluster its node is registered in. The
requesting Foghorn uses it to decide which addresses its edge may use. See
[Addresses between media nodes](#addresses-between-media-nodes).

**Who can be a source**: the reading node stores the bytes and serves them as
the tenant's, so a node's own word never makes it a source. Only Foghorn's
finalizers record an origin copy. A node's inventory report always records an
incomplete cache copy, whatever role it claims, and from a node outside the
platform-shared clusters it places only artifacts of tenants with access to
that node's cluster. Same-cell and cross-cell resolution both skip an origin
whose registered cluster may not serve the tenant (`control.FreshRelayOrigin`).

**What a peer can cost**: a `.dtsh` read stops at a size bound, and a clip cut
read from another node's Mist stops at the bytes its length can hold. On the
serving side one caller address may have 32 grant questions open at once; more
get `503` with `Retry-After`, so unknown grants cannot fill the control stream.

**Recursion invariant**: the peer-relay fallback only ever points at a
_local_ origin node. A cluster never returns another peer's relay URL, so
resolution cannot chain through clusters that point back at each other.

#### Resolve → authorize → adopt (requesting side)

Both viewer front doors share one path for vod/clip artifacts — including
processed-VOD outputs and finalized DVR-chapter artifacts, which are
`vod`-shaped rows:

- **`/play`** (`playback.go` `resolveRemoteArtifact`): playback_id resolved
  via Commodore names a remote `origin_cluster_id`.
- **Direct-edge STREAM_SOURCE** (`triggers/processor.go`): a viewer landed
  on an edge without going through `/play` (`vod+`/`processing+` stream
  names), so there is no local artifact row and no warm state; STREAM_SOURCE
  is the front door and runs the same chain via
  `control.ResolveAndAdoptRemoteArtifact`.

The chain: enforce the tenant peer allowlist on the origin cluster **and**
on any storage-redirect cluster (before dialing it — a compromised origin
must not point the tenant at a cluster outside its allowlist), federate via
`PrepareArtifact`, then **adopt** a local `foghorn.artifacts` pointer row
via the single shared upsert `adoptRemoteArtifactRow`:
`storage_location='s3'` always (the artifact's home is the authoritative
cluster's S3, which also keeps the row out of the freeze reconciler);
`status='ready'` and `federated_pointer=true` distinguish the local routing
pointer from a locally produced artifact;
`sync_status='synced'` only when origin returned a durable S3 URL, else
`'pending'`; re-adoption ratchets sync_status up to synced, never back down;
identity fields fill blanks only. Adoption and advancement of
`catalog_synced_rev` commit in one local transaction because origin-owned rows
are intentionally excluded from this cell's catalog projector. A delivered
signed artifact tombstone marks the pointer `deleted` and settles the resulting
local revision in the same authority-apply transaction. That tombstone follows the
origin's catalog projection, so the origin does not wait for it: once its delete
of a clip, VOD or DVR's chapters commits, and before the delete returns, it sends
every peer `ForwardArtifactCommand` `retire_artifact_pointer`. A peer holding a live
pointer asks the pointer's recorded origin `PrepareArtifact` and marks the pointer
`deleted` only on the origin's `artifact not found`, so the command carries no
authority of its own. A peer it cannot reach keeps serving until the tombstone
arrives. A bounded pointer purge
then removes the routing row after retention while preserving the signed
object-authority tombstone as the durable version/resurrection fence. A pointer
can own cell-local thumbnails or disposable cache copies; it does not own the
remote parent bytes. Purge installs a durable token and lease under the
shared thumbnail/authority asset lock. Discovery only admits pointer rows in
`status IN ('ready','deleted')`; fencing a ready cache pointer first terminalizes
it, then installs `federated_purge_token` and its lease before any external
cleanup. The worker uses the recorded derivative backend to
sweep bytes while the pointer remains terminal, and then rechecks token ownership
under that lock. A legacy pointer without destination rows may synthesize a local
destination only when its recorded backend fingerprint exactly matches this
cell's immutable backend fingerprint. Successful settlement removes thumbnail control rows and either
hard-deletes the parent or, when newer active authority arrived during cleanup,
restores it with `has_thumbnails=false`. Cleanup failure leaves the pointer
terminal and makes the lease reclaimable. Artifact authority apply takes this
same asset lock before its authority-identity lock, so projection and purge use
one order. Pointer age is read exclusively from
`federated_purge_eligible_at`; node reports, access metadata, storage-location
updates, thumbnail state, and re-adoption do not mutate it. The scheduled pass
runs after locally owned byte cleanup with its own lifecycle-cancelled two-minute
budget through the same bounded worker pool. A separate 30-second recovery
goroutine continues while that scheduled cleanup is busy and resumes every
expired tombstone, stale, and active-restore claim with at most eight concurrent
two-minute candidate budgets; claim release/deferral has its own five-second
database budget. Live artifact-node or chapter-ledger
rows prevent hard deletion. Signed object tombstones are terminal and reject
later active object authority rather than being reversed.
If no tombstone arrives, the same bounded job may evict a pointer past its cache-age threshold once
there is no unexpired active signed authority for its tenant and artifact. That
fallback removes routing metadata and its cell-local derivatives only; a later valid federation response may
recreate it.

Federated pointers are excluded from the local retention selector regardless
of `retention_until`; the origin cell owns byte retention. Re-adoption repairs a
legacy `active` pointer to `ready`, but it cannot revive a pointer covered by a
signed object-authority tombstone. An artifact hash already owned by another
tenant or by a genuine local artifact is never converted into a federated
pointer.

Adoption is **load-bearing, not best-effort**: `RelayResolve` deliberately
never federates by hash on a missing row (it has no requesting-tenant
context to enforce the allowlist), so a failed upsert fails the whole
resolution closed — better a retryable error than a relay URL whose byte
GET will 404 for the resolve-cache TTL with no self-heal.

Front-door **re**authorization: an adopted pointer row persists, but every
new STREAM*SOURCE/`/play` re-checks the row's authoritative cluster against
the tenant's \_fresh* `cluster_peers` envelope, so a revoked peer stops
serving on the next open.

#### RelayResolve (byte-serve time)

Helmsman's `/internal/artifact/*` relay encodes only (kind, hash, ext); on
a cold serve it sends `RelayResolveRequest` up the control stream and gets
back state (`PLAYABLE` / `SOURCE_MISSING` / freezing), a presigned media
GET (1h TTL, above the relay's refresh window), a `.dtsh` sidecar GET URL
(read-only; the durable index is published only by a staged freeze
attempt, together with the media or through the incremental
`TriggerDtshSync` path, never a direct relay PUT), expected size, and the
stream_internal_name for nested clip paths.
Resolution reads the **adopted local row only**. Two fallbacks apply before
404, in order: (1) a local origin node holds the canonical file
(hot-but-unsynced) → peer-relay grant, never naming the requesting node
itself; (2) the row points at a peer
cluster → federate via the adopted-row path (nil redirect authorizer: the
row's clusters were allowlist-checked at adopt time). A federated peer-relay
answer whose origin is the requesting node's own relay is dropped too: when
one Foghorn pool serves both the node's platform cluster and the artifact's
recorded cluster, the origin answer for a fresh chapter names the node that
produced it, and that node reads or builds the index from its own file. S3 authority is gated
on `sync_status='synced'` to close the post-processing race where `s3_url`
still points at the original upload while a rewritten container syncs.

#### MintStorageURLs (delegated writes)

The write-side mirror: a Foghorn that cannot mint locally for the tenant's
storage cluster asks the owning pool for a presigned PUT URL. The callee
validates, in order: federation service auth → `canLocallyMintFor`
(ownership claim) → artifact-type guard → tenant ownership + asset context
(local `foghorn.artifacts` first, Commodore
`Resolve*Hash`/`ResolveInternalName` fallback).

**Only `thumbnail` single-PUT (15min expiry) is supported.** Federated
ARTIFACT freeze — `clip`, `vod`, `dvr`, `dvr_segment`, `dvr_manifest` — is
rejected at this boundary with `federated_artifact_freeze_unsupported`:
there is no cross-cluster completion propagation, so the storage-owning
Foghorn's cache-healed row would never observe the upload and would strand
at `pending`. A thumbnail upload has no such round trip — the caller
consumes the returned `S3Key` immediately — so it is the one valid
delegated write. Full artifact federation returns only with the
descriptor/completion protocol. Outcomes are counted per reason
(`accepted`, `storage_not_owned_here`, `tenant_mismatch`,
`federated_artifact_freeze_unsupported`, …).

`DeleteStorageObjects` is the delete counterpart. The inbound cross-cluster RPC
surface is gated as one policy. With `FEDERATION_ENABLED=true`, the entrypoint both
registers the federation server and enables `QueryStream`, `PrepareArtifact`,
`NotifyOriginPull`, `PeerChannel`, `MintStorageURLs`, `CreateRemoteClip`,
`CreateRemoteDVR`, `DeleteStorageObjects`, `ForwardArtifactCommand`,
`MigrateArtifactMetadata`, and `ListTenantArtifacts`. With federation disabled,
the server is not registered and its zero-value gate still fails every RPC closed.

The trust boundary is the shared internal service credential held only by
provider-operated physical Foghorns. On PeerChannel and on every unary RPC the
caller cluster the call claims is bound to the caller's internal-CA node
identity (see "Peer identity is bound to the channel's certificate"), with
unauthenticated callers still admitted during the `v0.3.18` upgrade window.
Self-hosted Helmsmans neither receive that credential nor participate in
Foghorn federation. Third-party or sovereign Foghorns are not admitted; an
identity required on every call and caller-bound tenant authorization remain
prerequisites in
`docs/rfcs/service-identity-and-cluster-binding.md`.

When enabled, the delete flow is: the caller resolves the target key/prefix
from its **own** authoritative row and sends it; the callee validates
ownership/tenant/path-shape and deletes exactly that target (never
reconstructing from local rows, which may be cache-healed stubs). Not-found
targets return accepted=true for idempotent retries; auth/ownership/shape
failures never collapse into not-found success.

For `artifact_type=thumbnail`, the only accepted target is the exact
hash-scoped prefix `thumbnails/<artifact_hash>/`; it is intentionally not
tenant-prefixed. The authenticated tenant must still own the matching local
artifact row before the prefix can be deleted. Broader prefixes, alternate
hashes, individual keys, and traversal-shaped targets fail closed.

While the mutation surface is disabled, the artifact purge (`purge_deleted.go`)
also **excludes remote-owned rows** from its bytes+rows sweep: their bytes can't
be freed, so reaping them would fail forever and a page of them would starve
reapable local rows. They are retained (never lost) until cross-cluster deletion
is enabled.

#### Addresses between media nodes

A media node may use a private address of another node only when both nodes'
clusters have the same owner, or both are platform clusters. With different or
unknown owners, only public addresses are allowed. `pkg/noderelay` holds this
rule, and `control/relay_addresses.go` applies it:

- The receiving Foghorn decides for each use. Cluster owners come from the
  tenant's signed `TenantClusterGrant`s, the destination's cluster from its
  registration, and platform clusters from a list that is at most 15 minutes old.
  A source's cell can only name a cluster that its own signed grant gives it.
  What the source's side reports can never allow a private address. Missing,
  hard-expired or conflicting facts allow none. Foghorn makes no control-plane
  request for this. Update checks, below, are the exception.
- A decision that allows private addresses lasts at most 5 minutes, and ends
  sooner when a fact behind it expires.
- **DTSC** (`STREAM_SOURCE`, `/source`, `dvr+`, recording starts): for public
  addresses only, the reply has one checked IP literal, because MistServer would
  look a name up again. Saved pulls and placement keep the original URL. Bare
  stream names and recording sources get a literal for the same owner too,
  unless Foghorn cannot resolve the name. A kept name is not checked again by
  Foghorn when MistServer connects.
- **HTTP** (artifact peers and clip sources): only HTTPS. Helmsman refuses a
  plain HTTP URL before it connects (`noderelay.ErrPlainHTTP`), as every peer
  request carries the relay grant or media. Foghorn offers no artifact peer
  whose only relay origin is plain HTTP (a node with no seeded edge domain and an
  `http://` base URL) and logs the refusal with the node; the requester then
  uses storage. A plain HTTP peer URL in another cell's `PrepareArtifact`
  answer is dropped and logged the same way. An update warm-up probe of a
  plain HTTP base is not sent; the edge's Helmsman checks its own endpoint
  instead, as for an address Foghorn may not use. Helmsman checks each address when
  it connects, uses no proxy, and follows no redirects. A read from an artifact
  peer that gets no data for 2.5 seconds is given up. Only the stage timeout of
  its job, which is 2 to 15 minutes, ends a clip download, because MistServer can
  wait for more media. Foghorn sends `peer_relay_private_allowed` or the job
  parameter `source_private_allowed`. Without it, only public addresses are
  allowed. Clip jobs get a new decision at each dispatch.
- A Helmsman with a control protocol below 16 cannot check these addresses. For
  an HTTP fetch that only allows public addresses, Foghorn sends it no peer, and
  gives the clip job to another node or makes it wait. Same-owner fetches still
  work.
- **Recordings**: when MistServer needs a recording's source, Helmsman asks
  Foghorn (`DVRSourceRequest`). Foghorn only gives a source to the node that
  writes the recording. Helmsman keeps an answer with a private address in
  memory until it expires, and a refusal ends it at once. When Foghorn cannot
  read the recording or the signed authority in time, it does not answer, and
  the last answer counts until it expires. Recording starts and handoffs then
  send nothing, and recovery tries again. Without a valid answer, Helmsman
  allows public addresses only. A same-owner recording that needs a private
  address therefore cannot restart its input when Foghorn cannot decide and
  Helmsman has no valid answer.
- **Source credentials inside a cell**: a recording's source (start, handoff,
  recovery and every `DVRSourceRequest` answer) and a `/source` answer to a node
  that authenticated its lookup carry the `fwsrc` credential of that exact pull
  (`control.LocalSourcePullURL`). Foghorn records the pull for the source node
  against the publisher's current generation, or as a configured pull, and the
  source's Foghorn admits the DTSC connection as that pull
  (`AcceptedOutboundPull`), so it is not counted, placed or checked against the
  playback policy as a viewer. The writer of a recording keeps the publisher's
  runtime name. A pull that cannot be bound (no current publisher on that node,
  another runtime name, or a relay already recorded for that destination) is
  sent without a credential and the source evaluates it as a viewer.
- **Update checks**: Foghorn connects to the edge's base URL and compares its own
  cluster with the edge's. For clusters that are not on the platform list, it
  asks Quartermaster. Redirects fail the check. An edge with another owner that
  only has a private address cannot pass it.

Decisions apply to new connections and do not close running ones. They cannot
show who uses a public IP address. Tenants' own pull sources have a separate
rule, see [pull-streams.md](pull-streams.md).

#### Rolling DVR (dvr+) cross-cluster arrange

The rolling-DVR surface is not an artifact fetch — it is a live DTSC pull.
When STREAM_SOURCE fires for `dvr+<token>` on a cluster that is not
recording the source stream, `tryArrangeDVRCrossCluster`
(`triggers/processor.go`) consults the StreamRegistry's per-peer
`Locations` for a peer advertising a `RecordingNodeID`, gates that peer
against the tenant's fresh cluster-peer envelope (registry state can
outlive a revocation), and arranges an origin-pull from the recording node
via `federation.ArrangeOriginPull` — the viewer's edge then pulls the
rolling recording over DTSC. No advertised recording or a failed
arrangement → `offline:not_recorded`. Signed DVR authority includes both the
parent stream ID and its Mist routing name. A source-promoted remote DVR can
therefore build the same arrange request without requiring a local artifact row
or returning to Commodore.

#### DVR chapter replay

DVR archive playback does not use whole-artifact `PrepareArtifact`. A DVR can
run for months; replay is sliced into finalized chapter VOD artifacts:

1. Gateway calls Commodore `RetrieveDVRChapter` / `ListDVRChapters`.
2. Commodore validates tenant ownership, routes to the DVR's
   `origin_cluster_id`, and returns the chapter metadata. Each chapter
   carries a Commodore-minted, externally shareable `playbackId` (in
   `commodore.dvr_chapter_playback`) once the chapter has been dispatched
   for finalization. Active-but-unfinalized chapters carry no `playbackId`;
   the rolling DVR's own `playbackId` (`dvr+<dvr_internal_name>` surface)
   serves the in-flight portion.
3. Chapter playback flows through the standard artifact playback path —
   the chapter `.mkv` is a `chapter` artifact with VOD-shaped byte layout (with
   `origin_type='dvr_chapter'`, `library_visible=false`). Edges resolve
   the chapter playback_id through Commodore exactly the way they resolve
   any VOD playback_id, and serve it via the relay/block-cache path. The ID is
   a locator, not an allow: the chapter snapshots its parent DVR's public/JWT/
   webhook policy at registration and every normal playback gate enforces it.

Federation `PrepareArtifact` rejects DVR. Chapter replay uses the chapter
API + normal artifact playback; cross-cluster requests for the chapter use the
VOD relay/delete key shape. A federated chapter row is only a local routing
pointer: primary-media retention and byte-purge queries exclude every `federated_pointer`, so
a consuming cell cannot instruct the origin to destroy owned bytes when it
removes its pointer. Its local metadata row is eventually purged either after a
signed tombstone is durable, or after the pointer passes its cache-age threshold with no
unexpired active signed authority. A tombstone remains the stronger
resurrection fence; without one, a later valid federation response may recreate
the cache row. Cell-local thumbnail derivatives are fenced and swept before the
pointer row is removed. The control rows and pointer are finalized atomically;
live node copies or either of the chapter ledger's artifact references block the purge.

### Cross-Cluster Artifact Command Routing

When Commodore needs to delete/stop an artifact, it routes to the cluster that
owns it (push model). If the command arrives at the wrong Foghorn (stale cache,
race condition), Foghorn forwards it via ForwardArtifactCommand (safety net).

#### Push Model (Commodore → Foghorn)

1. Foghorn sends `cluster_id` in `ValidateStreamKey` during ingest
2. Commodore records `active_ingest_cluster_id` on the stream
3. On CreateClip, Commodore routes to the ingest cluster (not primary) while
   the ingest lease is fresh, and a historical range to the cluster whose
   recording holds it ([clips-dvr.md](clips-dvr.md#createclip-flow))
4. Clip/DVR/VOD DB records store `origin_cluster_id`
5. On DeleteClip/StopDVR/DeleteDVR/DeleteVodAsset:
   - Query `origin_cluster_id` from business registry
   - Resolve Foghorn address via `GetClusterRouting` peer list
   - Call the correct cluster directly

#### Forward Model (Foghorn → Federation Peer)

If Foghorn receives an artifact command for an artifact not in its local DB:

1. Try local handler (existing logic)
2. If `ErrNoRows` → iterate known federation peers
3. Call `ForwardArtifactCommand(command, hash, tenant_id)` on each peer
4. First peer that returns `handled=true` wins
5. If no peer handles → return NotFound to caller

Each peer attempt receives a fresh 10-second child deadline. A slow or failed
peer therefore does not consume the next peer's budget, while an earlier caller
deadline still caps the whole operation.

#### Tenant Operations Fan-Out

`TerminateTenantStreams` and the legacy `InvalidateTenantCache` compatibility
signal fan out concurrently to entitled cells and recorded ingest cells, not
just the primary cluster. Entitlement routing and ingest inventory are independent:
a failure in one still delivers to recipients known through the other, with
incomplete coverage remaining pending. A missing entitlement route does not hide
recorded ingest. Recorded cells remain targets after entitlement ends; a
permanently removed cell remains pending because cluster retirement is not
implemented. Signed tenant/object replacements use a separate durable per-cell
delivery ledger that also targets historical recipient cells. An invalidation
cannot delete or replace signed authority; partial compatibility fan-out failure
therefore does not turn still-valid authority into unknown state.

Origin-pull destination identity comes from the authenticated destination
node's locally registered virtual cluster. Foghorn's process `CLUSTER_ID` is not
a substitute because one control cell serves multiple media clusters. The
arrangement rejects an unavailable or mismatching node-cluster binding before
notifying the origin.

### Artifact Migration

```
Tenant moves preferred cluster from B to A:

1. Foghorn A: MigrateArtifactMetadata(tenant_id, source_cluster=B)
2. Foghorn A → Foghorn B: ListTenantArtifacts(tenant_id)
3. Foghorn B: returns all artifact metadata records
4. Foghorn A: INSERT ... ON CONFLICT DO NOTHING with origin_cluster_id = B
5. Playback requests for migrated artifacts use PrepareArtifact to fetch from B's S3
```

The bulk `ListTenantArtifacts` census has a 60-second wrapper deadline, and the
production federation connection pool uses the same transport ceiling. The
pool must never impose a shorter default that silently truncates the census.

## HA Model

In multi-replica Foghorn deployments:

- **Unary RPCs** (QueryStream, NotifyOriginPull, PrepareArtifact): LB round-robin. Any instance handles them via shared Redis state.
- **PeerChannel**: Leader-only. Redis-based leader election (SET NX, 15s TTL, renewed every 5s on telemetry tick). Leader opens and maintains all PeerChannel connections. If leader dies, lease expires, another instance acquires and reconnects.
- **Non-leader replicas**: Read the federated state the leader's PeerChannel writes — remote replications, remote live streams and remote artifacts. Peer addresses come from the versioned peer-hint contributions in Redis.
- **Calls to a peer cell's replicas** (`QueryPlacementCandidates`, `PreparePlacement`, `NotifyOriginPull`): every attempt runs under the caller's whole remaining deadline, which is never divided across replicas, so a call a replica makes on the caller's behalf inherits that budget undivided. The next replica is asked at once when the in-flight one is unreachable, and as a hedge when it has not answered within `remaining − max(remaining/3, 250 ms)`, capped at 3 s; the first answer wins and cancels the other attempt. With less than 250 ms left no remote call starts. The calls are idempotent by attempt id, so two replicas acting on one call record one result. Every Foghorn replica, leader or not, keeps a connection to every known replica of every peer control cell (re-read every 15 s), exempt from idle eviction and channel idleness, so a sub-second budget is never spent on a TCP and TLS handshake.
- **Circuit breakers**: a deadline expiry counts against a peer cell's breaker only when the call had (nearly) its full configured per-call timeout. An expiry of a deadline the caller shortened, such as a hedge attempt or an origin pull's 2 s cap, says the caller's budget ended, not that the cell failed; transport failures always count.

```
Peer B ──PeerChannel──→ [LB] ──→ Leader Instance ──writes──→ Redis
                                                               ↑ reads
                                  Replica Instance ──reads────┘
```

## Federation Events & Geo Enrichment

Federation events are emitted by Foghorn for every cross-cluster operation (peering, replication, artifact access) and ingested into ClickHouse (`periscope.federation_events`) via the standard analytics pipeline.

### Self-Geo Resolution

Each Foghorn resolves its own geographic coordinates at bootstrap:

1. Foghorn reads `NODE_ID` from env (set by CLI provisioning)
2. Sends `NodeId` in `BootstrapServiceRequest` to Quartermaster
3. Quartermaster JOINs `infrastructure_nodes`, returns full `InfrastructureNode` in response
4. Foghorn reads `ExternalIp` → GeoIP lookup → caches lat/lon/location in `handlers.SetSelfGeo()`

If `NODE_ID` is unset or the node has no `external_ip`, self-geo stays zero (graceful degradation).

### Remote Geo Is Not Exchanged

No peer reports its coordinates over the PeerChannel. The `PeerHeartbeat` geo fields exist on the
wire but have no sender and no consumer, so a remote foghorn's position is simply not known locally.

### Auto-Enrichment

`emitFederationEvent()` in federation handlers sets `local_lat`, `local_lon` from self-geo. All call
sites (peering, replication, artifact, redirect events) get that enrichment without per-site changes.
`remote_lat` and `remote_lon` are left NULL: `(0, 0)` passes `IsValidLatLon`, so writing a placeholder
would put every cross-cluster flow at Null Island rather than reading as unknown.

### ClickHouse Columns

Federation events carry `local_lat`, `local_lon`, `remote_lat`, `remote_lon` (all `Float64`). Periscope Ingest writes these in `processFederationEvent()`.

## Key Files

- `pkg/proto` - Service definition (13 RPCs, 8 PeerMessage payload types, 4 of them retired-but-accepted)
- `api_balancing/internal/federation` - FederationServer: all RPC handlers (incl. PrepareArtifact/MintStorageURLs/DeleteStorageObjects + canLocallyMintFor ownership gate)
- `api_balancing/internal/control/cross_cluster_artifact.go` - shared resolve→authorize→adopt path (`ResolveAndAdoptRemoteArtifact`, `adoptRemoteArtifactRow`)
- `api_balancing/internal/control/relay_resolve.go` - RelayResolve: byte-serve-time resolution for Helmsman's artifact relay
- `api_balancing/internal/federation` - FederationClient: pool wrapper for outbound RPCs
- `api_balancing/internal/federation` - PeerManager: lifecycle, discovery, telemetry, leader election
- `api_balancing/internal/federation` - RemoteEdgeCache: TTL-bound telemetry and leader/authority leases plus revision-fenced stream-peer membership (non-expiring while active; DB-coordinated cleanup after end); stream identity, playback index, and active replication live in control.StreamRegistry
- `api_balancing/internal/control` - StreamRegistry: unified per-stream identity + per-peer Locations + admission state; consumes StreamAdvertisement ingest via UpsertFederatedSource; records dest-side pulls via MarkReplicating and source-side outbound pulls via RecordOutboundPull
- `api_balancing/cmd/foghorn` - Wiring: FederationServer, FederationClient, PeerManager, RemoteEdgeCache, StreamRegistry (with NewRedisRegistryStore + StartSweeper)

## Gotchas

- **Leader-only PeerChannel**: Only one Foghorn instance per cluster runs persistent PeerChannel connections. Loss of leadership triggers `disconnectAllPeers`; peers reconnect to the new leader via LB. Non-leaders still serve unary RPCs.
- **Demand-driven discovery is the fast path**: Peers are usually discovered from stream validation responses (sub-second), not from 5-min polling. The complete peer hints are committed with the admission obligation; only the federation leader imports them and atomically CAS-replaces the generation's complete membership before broadcasting live state. Conflicting captured endpoints contribute no address authority; current leased Quartermaster discovery must resolve the conflict.
- **StreamAdvertisement eliminates control plane in steady state**: Once PeerChannel is open, peers build a local stream directory (playback_id reverse-index) from StreamAdvertisement messages. Viewer routing can skip Commodore resolve entirely. The directory lives in `control.StreamRegistry` as `Locations[peer_control_cell]` entries; `withdrawFederatedSource` (IsLive=false in the next ad) drops the peer's Location and, if no Locations remain, the whole entry plus its playback_id reverse-index. Serving gates each federated edge on a 30s `AdTimestamp` window; `SweepStaleLocations` is a 5-min janitor for peers that stop advertising without a clean withdrawal, not the freshness gate. Ads also keep the registry's stream identities warm during a Commodore outage (peer-fed entries refresh `cached`, so the stale-serve fallback in `docs/architecture/foghorn-ha.md` rarely engages for federated streams).
- **Ad-fed edges feed placement destination discovery**: `PeerStreamEdge` carries per-edge scoring data including `ram_used`/`ram_max`; the receiver stores it as `Location.EdgeCandidates`. Live viewer resolution no longer merges these into a legacy candidate set — the placement path reads them directly when deciding whether another cell holds a relayable copy (`placement_live_paths.go`, `placement_configured_paths.go`), gated on a 30s advertisement-freshness window and on the edge being an origin rather than a replica. `QueryStream` remains for the candidates this cell returns to a querying peer and for stored-media resolution; it is a single directed call, never a fan-out.
- **Tenant filtering in shared-lb**: `QueryStream` filters EdgeCandidates by `tenant_id` so tenants on shared clusters only see their own edges.
- **CapacitySummary is a proto shell**: Received but not stored yet. Reserved for dCDN marketplace capacity trading.
