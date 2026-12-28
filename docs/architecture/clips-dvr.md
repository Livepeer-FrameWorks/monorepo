# Clip/DVR Registry Architecture

## Architecture Overview

```
┌─────────────┐     ┌─────────────┐     ┌─────────────┐     ┌─────────────┐
│  Commodore  │     │  Periscope  │     │  Signalman  │     │   Foghorn   │
│  (Control)  │     │ (Analytics) │     │ (Real-time) │     │   (Media)   │
├─────────────┤     ├─────────────┤     ├─────────────┤     ├─────────────┤
│ Business +  │     │ Transient   │     │ Live Kafka  │     │ Artifact    │
│ Catalog     │     │ Overlay     │     │ Events      │     │ Operations  │
│ - ownership │     │ - hasLocal  │     │ - progress  │     │ - storage   │
│ - titles    │     │   Copy      │     │ - stage     │     │ - S3 sync   │
│ - stream    │     │ - live      │     │ - errors    │     │ - routing   │
│ - retention │     │   progress  │     │             │     │             │
│ - sync/s3   │     │             │     │             │     │             │
└─────────────┘     └─────────────┘     └─────────────┘     └─────────────┘
       │                   │                   │                   │
       └───────────┬───────┴───────────────────┴───────────────────┘
                   │
            ┌──────▼──────┐
            │   Gateway   │
            │  (GraphQL)  │
            │ Field-level │
            │  Resolvers  │
            └─────────────┘
                   │
            ┌──────▼──────┐
            │  Frontend   │
            │  1 Query    │
            └─────────────┘
```

## Service Responsibilities

| Service       | Role          | Data                                                                                                                                | Query Pattern                                                     |
| ------------- | ------------- | ----------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------- |
| **Commodore** | Control Plane | Business registry (ownership, titles, stream, retention) + durable lifecycle catalog (sync/finalize/freeze, size, duration, tracks) | `ListStorageArtifacts` — one unified catalog query for every kind |
| **Periscope** | Analytics     | Transient overlay only (`hasLocalCopy` — present full local node copy, live progress)                                               | Gap-fill on top of the durable catalog                            |
| **Signalman** | Real-time     | Live Kafka events                                                                                                                   | GraphQL subscriptions                                             |
| **Foghorn**   | Media Plane   | Artifact operations (storage, S3 sync, routing)                                                                                     | Internal gRPC for mutations                                       |

## GraphQL Data Flow

### Queries (Initial Load)

Frontend executes a single GraphQL query:

```graphql
query GetClips($streamId: ID, $first: Int, $offset: Int) {
  storageArtifactsConnection(
    input: { kinds: [CLIP], streamId: $streamId, first: $first, offset: $offset }
  ) {
    nodes {
      # Business metadata → Commodore
      id
      hash
      playbackId
      streamId
      title
      createdAt
      expiresAt

      # Durable lifecycle state → Commodore catalog (projected from Foghorn)
      status
      sizeBytes
      storageLocation
      isSynced # Boolean (nullable — null when lifecycle state unavailable)
      isFinalized # Boolean (nullable — null when lifecycle state unavailable)
      # Observed placement overlay → Periscope (present full local node copy: origin or cache)
      hasLocalCopy # Boolean (nullable — null when placement overlay unavailable)
    }
  }
}
```

Gateway handles this as:

1. **Single resolver** calls Commodore `ListStorageArtifacts` → returns the unified catalog row
   for every kind (clip/DVR/chapter/VOD), carrying both the business metadata AND the durable
   lifecycle facts (`syncStatus`/`isSynced`/`isFinalized`/`storageLocation`/duration/tracks). These
   lifecycle facts are the durable catalog projection written by the Foghorn artifact reconciler
   (`UpdateArtifactCatalogSnapshot`), so they survive a Periscope rebuild.
2. **Transient overlay** — the observed placement signal (`hasLocalCopy` = a full local node copy
   exists on at least one node, origin or cache, plus live progress) is gap-filled from Periscope's
   node-copy placement on top of the durable catalog; it is never sourced from the catalog's
   `frozen_at`, and is **nullable** — null means the placement overlay is unavailable (unknown), NOT
   `false`. The durable fields (`isSynced`/`isFinalized`) are never overwritten by the overlay. The
   former overloaded `isFrozen` field is removed, and so is the duplicate `isHot` field (`hasLocalCopy`
   is now the single canonical placement field): the durable "in S3" fact is `isSynced`, and the
   S3-only / read-through-relay state is **derived** by consumers as `isSynced && hasLocalCopy === false`
   (only claimed when sync is confirmed AND the overlay reports no local node copy; never claimed while
   `hasLocalCopy` is null/unknown).
3. Gateway returns the unified response.

### Subscriptions (Live Updates)

```graphql
subscription {
  tenantEvents(
    types: ["clip.ready", "clip.failed", "recording.ready"]
    streamId: "stream-id-here"
  ) {
    id
    type
    time
    data {
      ... on ClipReady {
        artifact {
          artifactId
          playbackId
        }
        sizeBytes
      }
      ... on ClipFailed {
        artifact {
          artifactId
        }
        reason
      }
      ... on RecordingReady {
        artifact {
          artifactId
        }
        durationMs
      }
    }
  }
}
```

Foghorn `domain.events` (public clip/recording/upload types) → Signalman `CHANNEL_EVENTS` →
Bridge `tenantEvents` (type and stream filters) → Frontend. Public events carry no progress, file
paths, storage URLs, or node IDs; queued/processing progress is read from the artifact catalog and
`vodUploadStatus`.

### Mutations (Create/Delete)

Mutations still route through Commodore → Foghorn:

```
Frontend → Gateway → Commodore.CreateClip → Foghorn.CreateClip
```

## State Classification

| State Type                  | Description                                                                    | Owner                                                        | Storage                             | Query Source                           |
| --------------------------- | ------------------------------------------------------------------------------ | ------------------------------------------------------------ | ----------------------------------- | -------------------------------------- |
| **Business Registry**       | tenant_id, user_id, stream_id, title, description, retention                   | Commodore                                                    | PostgreSQL                          | `ListStorageArtifacts` (unified)       |
| **Durable Lifecycle State** | sync_status, is_synced, is_finalized, storage_location, size, duration, tracks | Commodore catalog (projected from Foghorn by the reconciler) | PostgreSQL                          | `ListStorageArtifacts` (same row)      |
| **Artifact Operations**     | node assignments, S3 sync orchestration                                        | Foghorn                                                      | PostgreSQL (`foghorn.artifacts`)    | Internal gRPC only (never read live)   |
| **Transient Overlay**       | `hasLocalCopy` (present full local node copy: origin or cache), live progress  | Periscope                                                    | ClickHouse `artifact_state_current` | Gap-fill on top of the durable catalog |
| **Real-time Events**        | Live progress updates, stage changes                                           | Signalman                                                    | Kafka passthrough                   | GraphQL subscriptions                  |

Note: the durable lifecycle fields (`syncStatus`/`isSynced`/`isFinalized`/`storageLocation`) come from the Commodore catalog row, written by the single-writer reconciler projection from `foghorn.artifacts` — so they survive a Periscope rebuild. `isExpired` is derived from `retention_until`. Only the ephemeral placement overlay — `hasLocalCopy` (present full local node copy on at least one node, origin or cache; nullable = unknown), plus live progress — is sourced from Periscope. There is no `isFrozen` field and no duplicate `isHot` field; `hasLocalCopy` is the single canonical placement field. S3-only / read-through-relay is derived as `isSynced && hasLocalCopy === false`.

Clip duration retains the requested length until a measured duration arrives; an
absent measurement must not block processing/failure projection into its non-nullable
duration column. DVR/VOD durations remain nullable. The Library refreshes its loaded
catalog window every ten seconds while visible and authenticated, without resetting
pagination. A filter, identity, or navigation change discards an in-flight background
result. Lifecycle events are not a substitute for the authoritative catalog snapshot.

### Data Flow During Processing

```
Helmsman (progress update)
    │
    ▼
Foghorn (updates foghorn.artifacts)
    │
    ▼
Decklog (Kafka event with tenant_id, user_id, stream_internal_name)
    │
    ├──▶ Periscope Ingest (writes to ClickHouse artifact_state_current)
    │
    └──▶ Signalman (broadcasts to WebSocket subscribers)
```

### Foghorn Context Storage

Foghorn stores denormalized context for event emission fallbacks:

```sql
foghorn.artifacts (
  artifact_hash VARCHAR(32) PRIMARY KEY,
  internal_name VARCHAR(64),           -- Artifact routing name (MistServer stream: vod+{this})
  stream_internal_name VARCHAR(255),   -- Source stream routing name (the live stream this was clipped/recorded from)
  tenant_id UUID NOT NULL,             -- Required; denormalized for routing
  user_id UUID,                        -- Denormalized fallback
  ...
)
```

Foghorn prefers Commodore for canonical context and falls back to these fields when Commodore is unavailable.

## Database Schema

Schemas: `pkg/database/sql/schema` (clips, dvr_recordings), `pkg/database/sql/schema` (artifacts, artifact_nodes), `pkg/database/sql/clickhouse` (artifact_state_current, artifact_events).

**Storage model**: `artifacts` = canonical artifact lifecycle and cold-sync state (1 row per artifact). `artifact_nodes` = warm storage cache (which nodes have local copies, N rows per artifact).

## gRPC API

### Commodore InternalService

```protobuf
// Register a new DVR recording in the business registry (Foghorn → Commodore
// during StartDVR; mints the DVR hash, business row, and creation intent).
// Clips and VOD register their business rows directly in Commodore's CreateClip /
// CreateVodUpload; there is no RegisterClip/RegisterVod RPC.
rpc RegisterDVR(RegisterDVRRequest) returns (RegisterDVRResponse);

// Resolve clip hash to tenant context (for analytics enrichment and playback)
rpc ResolveClipHash(ResolveClipHashRequest) returns (ResolveClipHashResponse);

// Resolve DVR hash to tenant context (for analytics enrichment and playback)
rpc ResolveDVRHash(ResolveDVRHashRequest) returns (ResolveDVRHashResponse);

// Resolve artifact playback ID to artifact identity (clip/dvr/vod)
rpc ResolveArtifactPlaybackID(ResolveArtifactPlaybackIDRequest) returns (ResolveArtifactPlaybackIDResponse);

// Resolve artifact internal routing name to artifact identity (clip/dvr/vod)
rpc ResolveArtifactInternalName(ResolveArtifactInternalNameRequest) returns (ResolveArtifactInternalNameResponse);
```

## Data Flows

### CreateClip Flow

```
Gateway -> Commodore.CreateClip(tenant_id, stream_id, timing)
  |
  +-- 1. Validate tenant owns stream
  +-- 2. Generate clip_hash
  +-- 3. INSERT into commodore.clips
  |
  +-> Foghorn.CreateClip(clip_hash, timing, stream_internal_name)
        +-- 4. INSERT into foghorn.artifacts (status='requested')
        +-- 5. Resolve source kind (live, rolling DVR, or finalized chapter)
        +-- 6. Queue processing job for canonical MKV output
        +-- 7. Processing result finalizes foghorn artifact state
```

Each cell keeps its own chapter ledger, and Foghorn cuts a clip only from its
own ledger, so Commodore picks the cell before step 2:

- While the stream's ingest lease is fresh, the ingest cell.
- Once it has expired, a range given in Unix time (absolute, duration from
  `start_unix`) goes to the cell whose recording holds it. Commodore lists the
  origin cells of the stream's recordings whose capture window can hold the
  range (`ListClipChapterOriginClusters`). When any lies outside the tenant's
  default cell, it asks each cell the tenant is entitled to which chapter its
  CreateClip would cut the range from (`DVRControlService.FindClipChapterCoverage`,
  service authentication only, the same `ListDVRChapterOverlaps` selection
  the clip source dispatch uses). A cell qualifies when that chapter holds the
  whole range without a gap and is registered in `commodore.dvr_chapter_playback`
  under one of the stream's recordings originating on that cell. Exactly one
  qualifying cell receives the create. None leaves the tenant route, whose
  Foghorn applies its own best-effort coverage. Two qualifying cells, an
  unreachable entitled cell, or a cell without the lookup fail the request
  before a creation intent exists.
- Any other request, the tenant route.

The caller's `cluster_id` never chooses the cell.

### ResolveViewerEndpoint Flow

```
Gateway -> Commodore (proxy) -> Foghorn.ResolveViewerEndpoint
  |
  +-- LIVE: In-memory state lookup
  |
  +-- CLIP:
  |     +-- 1. Query foghorn.artifacts for storage info
  |     +-- 2. Query foghorn.artifact_nodes for available nodes
  |     +-- 3. Return playback URL
  |
  +-- DVR: Same pattern as CLIP
```

### Analytics Enrichment Flow

```
Helmsman -> Foghorn (ClipLifecycle event with request_id + clip_hash)
  |
  +-- 1. Lookup clip context by request_id in foghorn.artifacts
  +-- 2. Resolve canonical context via Commodore.ResolveClipHash(clip_hash)
  +-- 3. If Commodore unavailable, fall back to denormalized tenant_id/user_id
  +-- 4. Emit enriched event to Decklog with tenant_id/user_id/stream_internal_name
```

### Freeze Flow (S3 Sync) and Cold-Artifact Playback

```
FREEZE (warm -> cold, S3 upload):
  1. Foghorn claims the freeze attempt, binding the exact canonical object key into
     artifacts.sync_object_key, and SERVER-MINTS the attempt id. It then starts a multipart upload to the
     attempt's own, unserved media key (sync_object_key + ".att-" + attempt_id), records the store's upload id
     and the expected size on that key's freeze_publication_ledger row, and sends
     FreezeRequest(artifact_hash, attempt_id) with one presigned URL per part. Media of every size takes this
     path: parts are at least 64 MiB, at most 1000 of them so the URLs fit one control message, and a small
     file is one part. The size comes from the node's inventory, so a copy whose size is not reported yet
     waits. A node below MultipartFreezeProtocolMin keeps its files and they are retried once it is updated.
     The same grant carries a presigned PUT for the attempt's .dtsh index staging key
     (sync_object_key + ".dtsh.staging." + attempt_id). Only a lifecycle-ready (status='ready') artifact is
     claimable. A node-requested permission has a 20 s budget inside the node's
     30 s wait, so a multi-second database write stall delays the grant instead of denying it. When the claim
     call itself fails, its COMMIT may still have landed, so Foghorn releases the attempt under its identity to
     sync_status='failed' (waiting on the row lock of a commit still in flight) and the failed-freeze retry
     re-drives the artifact; nothing is left in_progress under an attempt no node received.
  2. Helmsman uploads the .dtsh index to its staging URL and then the media parts, four at a time with each
     part retried on its own, and echoes the attempt id at completion with dtsh_included. It fails the attempt
     when the file does not hold exactly the expected size. It holds URLs for parts only, so it can neither
     create the media object nor change it once it exists. Its progress reports renew the attempt at most once
     a minute, so stale recovery (30 minutes without progress) never resets an upload that still advances. A clip's index exists
     before the clip is published; a VOD (including a DVR chapter) without one is booted in Mist to write it.
     A failed index upload fails the attempt; an index that cannot be generated leaves the media to sync alone,
     and the incremental TriggerDtshSync path publishes the index once the node reports it.
  3. On completion Foghorn lists the parts from the store, checks every number and size, completes the upload
     and HEAD-verifies the object. The store joins the parts, so media is never copied. A lost reply is
     resolved by the object itself: only a completion of this upload can have created it. The small .dtsh index
     is HEAD-verified in staging and copied conditionally to its own version key (".dtsh.att-" + attempt_id).
     All of this is OUTSIDE the transaction; the guarded transaction then atomically FLIPS the authoritative pointers
     artifacts.active_object_key (and s3_url / vod_metadata.s3_key) and active_dtsh_key, and sets
     sync_status='synced' with dtsh_synced. A synced artifact therefore carries its index from the moment any
     reader is handed its S3 URL, and a cold reader in another cell reads the stored index instead of having
     Mist rebuild it from the media. Publishing to a fresh key never overwrites a served object, so a rollback
     can never expose uncommitted bytes. A superseded previous version and the index staging object are durably
     enqueued for cleanup. An abandoned attempt's ledger row carries its upload id to the cleanup queue, where
     the upload is aborted before the key is deleted. The node's reported URL is not trusted.
  4. While the reporting node still has a warm copy, artifacts.storage_location remains 'local'
  5. If a remote-origin warm copy is evicted later, Foghorn removes that node cache and may mark the artifact S3-resident
  6. An artifact that turns terminal (deleted, expired, aborted) while sync_status='in_progress' (an aborted
     multipart upload, a delete during a freeze) is settled to sync_status='failed' by a database trigger,
     for every terminal writer; retry selection reads only status='ready' rows, so it is never retried

COLD PLAYBACK (no local copy, read-through from S3):
  1. Foghorn picks any storage-capable edge for the cold artifact
  2. Mist STREAM_SOURCE points at Helmsman's local relay URL
  3. Helmsman's read-through relay resolves the block via Foghorn's
     RelayResolve (presigned S3 GET URL minted by the origin/storage cluster)
  4. Relay streams bytes block-by-block; nothing is bulk-copied to disk
```

Inside Helmsman the relay (`api_sidecar/internal/relay/`) materializes those bytes three ways: from the
canonical local file when the artifact is warm, from S3 into disk when it is cold and the node is healthy,
and from S3 straight to socket when the node is under pressure and must not write. Cold reads that do land
on disk go into a per-asset `<asset>.blocks/` read-through cache of fixed 32 MiB blocks
(`api_sidecar/internal/relay/blockcache.go`). `meta.json` binds a generation to the artifact, upstream
object, size and block size. Replacement detaches the old directory under the per-directory identity
lock, then schedules bounded asynchronous deletion outside that lock. The triggering viewer does not
wait for recursive deletion; failed or saturated cleanup leaves a retired directory for pressure GC,
which reclaims retired generations before live caches without emitting asset lifecycle events.
Active cache directories are evicted like any
other warm file, ranked by heat rather than plain age: the relay touches `HeatTracker` with the `.blocks`
dir as key on warm-block reads, and the cleanup monitor sorts on that access count and recency
(`api_sidecar/internal/handlers/cleanup.go`), so a lease-free cache that is still being played is retained
over one that filled and was never read. Resolution metadata from `RelayResolve` (presigned media URL,
expected size, `.dtsh` sidecar URLs) is TTL-cached in memory. The cache entry ends at 80% of the
`url_ttl_seconds` Foghorn returns and at least 30 s before the earliest expiry signed into its presigned
URLs (`X-Amz-Date` + `X-Amz-Expires`). Foghorn bounds that TTL the same way: a cross-cell resolution
forwards the origin cell's 15-minute presigned GETs with a TTL ending one minute before their signed expiry.
When an upstream still answers 401/403 (an expired presigned URL, a dead peer-relay grant), the relay
re-resolves through Foghorn once and resends that request, including a HEAD, a `.dtsh` fetch, and a block
fetch in the middle of a long ranged response; Mist never receives the store's authorization error. A
refusal that survives the re-resolve is answered 502. S3 and peer-relay fetches use a bounded client
(`api_sidecar/internal/relay/upstream.go`): 10 s dial and TLS handshake, 30 s to response headers (a peer
answers only once its own cold fetch has a first byte), and a body read that waits 2.5 s for a byte, half
of Mist's 5 s source read budget, ends the fetch. An import source gets 30 s for that wait. A cold block that lands on disk is copied by one block
fill per (asset, block) (`api_sidecar/internal/relay/blockfetch.go`) that belongs to no reader: every reader
of the block, the one that started it, concurrent ones and retries alike, reads the block's tmp file as the
fill extends it, so the first byte reaches Mist as it arrives from the upstream, and Mist abandoning a read
after its 5 s budget neither aborts the fill nor makes its retry fetch the block from the start. A fill
whose upstream body fails mid-block requests the rest again from the first byte not yet written, at most
twice; a resume refused because the presigned URL expired meanwhile re-resolves through Foghorn on the
fill's own behalf, so it succeeds after every reader of the block has left, and resumes from the same byte
on the fresh URL. A fill that still ends early keeps the bytes it wrote, and the next fill of that block
requests only the rest. A playback reader whose fill cannot write the cache streams the rest of its span
from the upstream without caching it; a processing input fails instead. Memory-only reads (a node under
disk pressure) share a fill of the block held in memory in the same way, for at most four blocks at once;
its bytes stay for 10 s after the fill ends so the retry of a reader that gave up reads them, and a memory
fill that ended early is resumed from them. A memory-only read that finds four memory fills running
streams its block from the upstream on its own. An object without a catalog size (a URL import's source)
is sized by one upstream probe per object that likewise belongs to no reader: it runs for up to 40 s (the
tenant-source dial and header bounds), every reader waits on it, and a size or a status a retry would get
again (404, 410, other non-auth 4xx) is kept for 10 s for Mist's next retry. A processing input's source
that the probe hears refuse is noted for the processing job, which fails the import with that status as
it arrives instead of booting the input again; a slow 404 is learned from one request. `.dtsh` sidecars are
served from disk when present, fetched from S3 or the origin's peer relay when Foghorn has one, and 404'd
otherwise so Mist generates and PUTs one (`api_sidecar/internal/relay/dtsh.go`). Mist reads media through
the relay, so its own check of a header against its source file's age never runs; the relay does it. A
sidecar on disk is served only while it describes the media the node serves: next to a full media file it
must not be older than the file (every writer of a node's media file indexes it afterwards), and next to a
block cache the current resolution must name the object the blocks came from. A sidecar of a superseded
version (a chapter finalized again) is removed and the current one fetched or generated. Foghorn only
names a node copy of the artifact's current size as a peer-relay origin or as the source of the stored
index, and a node never uploads an index older than its media file. Mist receives no sidecar
byte until the relay has the whole sidecar and validated it, so the whole fetch is bounded at 4 s, under
Mist's 5 s read budget; a sidecar body that waits 1 s for a byte is requested again from the first byte not
yet copied, at most twice, inside that bound. A store that still did not deliver the sidecar is answered 503
with `Retry-After`; only a store that reports the sidecar missing or invalid gets the generation 404.

## Service Events Audit (service_events)

- **Commodore** emits `artifact_registered` ServiceEvents when clip/DVR/VOD registry records are created.
- **Commodore** emits `media.retention_policy.changed`, `media.retention.override_applied`, and `media.retention.override_reset` ServiceEvents for retention policy changes and per-asset override changes.
- **Foghorn** emits the typed clip/DVR/VOD lifecycle event (MistTrigger analytics); it does not emit a derived `artifact_lifecycle` ServiceEvent. The analytics ingest service fans that event out into the `artifact_state_current` overlay and the `artifact_events` history.
- ServiceEvents are metadata-only; lifecycle analytics flow through Periscope.

## Cross-Cluster Artifact Access

When a viewer requests a clip or VOD that lives on a remote cluster, Foghorn uses the `PrepareArtifact` FoghornFederation RPC to obtain either a time-limited presigned S3 URL (when the bytes are synced to S3) or a node-specific peer-relay URL with an opaque capability grant (when an origin node still holds the canonical full file locally but S3 sync is pending). The grant carries no signing key — the origin node's Helmsman authorizes each pull online with its own Foghorn. Peer-relay reads do not require sharing S3 credentials across clusters and do not wait on S3 sync. DVR archive playback uses chapter VOD artifacts: each finalized chapter is a regular VOD-shaped artifact (`origin_type='dvr_chapter'`, `library_visible=false`) addressed by a Commodore-minted, shareable `playbackId` and protected by the parent DVR policy snapshotted at registration, so cross-cluster chapter playback follows the same `PrepareArtifact` rules as any other VOD.

### Flow

```
Viewer → Foghorn A (clip/VOD not on local nodes, not in local S3)
  → ArtifactAdvertisement from PeerChannel: Cluster B has the artifact
  → PrepareArtifact RPC → Foghorn B
      1. Lookup foghorn.artifacts by hash + tenant_id
      2. If sync_status='synced': mint presigned S3 GET URL
      3. Else if a local origin node has role='origin', is_complete=true:
         mint an opaque peer-relay grant and return peer_relay_url +
         peer_relay_grant_id pointing at that node's Helmsman
      4. Else: return Ready=false (Foghorn A surfaces 503; freeze
         pipeline lands bytes independently)
  → Foghorn A returns a local Helmsman relay URL to Mist via the
    STREAM_SOURCE trigger chain. Helmsman's read-through relay then calls
    RelayResolve to obtain the S3-presigned or peer-relay+grant URL,
    attaching the grant as Authorization: Bearer when it's a peer URL.
```

DVR chapter listing (read-only metadata, not playback bytes) flows through:

```
Viewer/Webapp → Gateway GraphQL dvrChapter/dvrChapters
→ Commodore validates tenant ownership (assertDVRTenant accepts dvr_hash, UUID, or playback_id)
→ Origin Foghorn reads foghorn.dvr_chapters for the requested range
→ Returns chapter metadata + Commodore-minted playbackId for each playable chapter
→ Viewer player resolves each chapter playbackId through the standard VOD playback path
```

### PrepareArtifact Request/Response

```protobuf
message PrepareArtifactRequest {
  string artifact_id = 1;        // Artifact hash
  string clip_hash = 2;          // Clip hash fallback alias
  string requesting_cluster = 3;
  string artifact_type = 4;      // "clip", "vod", or "dvr_chapter" — chapters are VOD-shaped
  string tenant_id = 5;
}

message PrepareArtifactResponse {
  string url = 1;                     // Presigned S3 GET URL (clip/vod single file)
  uint64 size_bytes = 2;
  bool ready = 3;                     // Immediately available?
  reserved 4;                         // retired est_ready_seconds — callers fail-fast on Ready=false
  reserved "est_ready_seconds";
  string error = 5;
  map<string, string> segment_urls = 6; // segmented non-DVR artifacts
  string format = 7;                  // mp4, m3u8, etc.
  string internal_name = 8;           // Artifact routing name (vod+{this})
  string stream_internal_name = 9;   // Source stream routing name
}
```

Key design choice: cross-cluster access works in two flavors. (a) When the artifact is on S3 (`sync_status='synced'`), `PrepareArtifact` returns a presigned GET URL. (b) When it's not yet on S3 but an origin node still holds the canonical full file on disk (`role='origin'`, `is_complete=true`, recently-seen), `PrepareArtifact` returns a node-specific `peer_relay_url` + opaque `peer_relay_grant_id` (authorized online by the origin Foghorn, no key on the edge) — same viewer UX, just block-fetched from the origin node's Helmsman instead of S3, no S3-sync wait. Only when neither qualifies does `PrepareArtifact` return `ready=false`; the requesting Foghorn surfaces a 503 (no polling, no async-prep ceremony). The freeze pipeline (driven by the artifact reconciler, kicked on VOD processing-complete and per-segment DVR sync, not by `PrepareArtifact`) lands the bytes asynchronously; the next viewer attempt picks up where the failed one left off. Chapter VOD artifacts follow the same rule — each finalized chapter is registered as an origin row at finalize time and is immediately eligible for peer-relay even before its own S3 sync completes.

See `docs/architecture/federation.md` for the broader FoghornFederation protocol and `docs/architecture/stream-replication-topology.md` for how STREAM_SOURCE routes to PrepareArtifact for VOD/artifacts.

### Cross-Cluster Artifact Command Routing

Artifact **read** operations (playback) use `PrepareArtifact` (described above).
Artifact **write** operations (delete, stop) use a hybrid push+forward model:

**Push (Commodore → correct Foghorn):**

- `origin_cluster_id` in `commodore.clips` / `commodore.dvr_recordings` / `commodore.vod_assets`
  determines which cluster's Foghorn receives the command.
- Commodore resolves Foghorn address from `GetClusterRouting` peer list
  (`foghorn_grpc_addr` field on `TenantClusterPeer`).

**Forward (Foghorn → federation peer):**

- If a Foghorn receives a delete/stop for an artifact not in `foghorn.artifacts`,
  it forwards via `ForwardArtifactCommand` to federation peers.
- This handles stale `origin_cluster_id` (race between artifact migration and command).

Related source files:

- Command routing: `api_control/internal/grpc` (`resolveFoghornForArtifact`)
- Forward handler: `api_balancing/internal/federation` (`ForwardArtifactCommand`)
- Forward trigger: `api_balancing/internal/grpc` (`forwardArtifactToFederation`)

### Related Source Files

- Federation server handler: `api_balancing/internal/federation` (`PrepareArtifact`)
- Proto definitions: `pkg/proto`
- STREAM_SOURCE → artifact resolution: `api_balancing/internal/triggers` (`handleStreamSource`)
- Artifact advertisement: `api_balancing/internal/federation` (`ArtifactAdvertisement`)

## Resilience

- **Playback when Commodore is down**: No cache fallback — playback resolution returns an error.
- **Creation when Foghorn fails**: Commodore record remains (useful for billing/audit); client can retry.
- **Tenant context fallback**: Foghorn stores denormalized `tenant_id`/`user_id` in `foghorn.artifacts`. Analytics handlers try Commodore first, fall back to local fields if unavailable.

## Local Storage Management

### Edge Node Disk Pressure Eviction

Helmsman nodes manage local storage pressure independently to avoid disk exhaustion:

| Parameter           | Default | Description                                                   |
| ------------------- | ------- | ------------------------------------------------------------- |
| `cleanupThreshold`  | 90%     | Start eviction when disk usage exceeds this                   |
| `targetThreshold`   | 80%     | Evict until disk usage falls below this                       |
| `MinFreeBytes`      | 1 GiB   | Write-path free-space guard used before local artifact writes |
| `minRetentionHours` | 1 hour  | Never evict artifacts younger than this                       |

> **Important:** Local storage retention is **best-effort**. Under disk pressure,
> artifacts may be evicted from edge nodes before central retention expires.
> This does not change S3-backed copies or central database records.

The cold-storage manager also has separate freeze thresholds: by default it starts
freezing at 85% usage, targets 70% after freeze operations, and deletes even
frozen copies above 95%.

Every percentage above is a share of the media storage space, not of the raw
filesystem: the filesystem minus a fixed 10 GiB system reserve
(`storage.SystemReserveBytes`), further capped by
`HELMSMAN_STORAGE_CAPACITY_BYTES` when set. Edge media shares the root
filesystem with the journal (capped at 2 GiB), container logs, the trigger WAL
and control outbox, Mist and Helmsman state, and the next edge image during an
upgrade. A fixed reserve keeps that headroom on small disks, where 5% of the
filesystem would be a few hundred MiB.

## Retention and Cleanup Jobs

Three background jobs manage artifact lifecycle:

| Job                | Interval | Action                                                 |
| ------------------ | -------- | ------------------------------------------------------ |
| `RetentionJob`     | 1 hour   | Soft-delete expired artifacts (status='deleted')       |
| `OrphanCleanupJob` | 5 min    | Send delete requests to Helmsman for deleted artifacts |
| `PurgeDeletedJob`  | 24 hours | Hard-delete from DB + S3 (when no active node copies)  |

**Library visibility vs. byte recovery.** An asset disappears from `/library` at
**soft-delete**, not at hard-delete: when `RetentionJob` sets `status='deleted'`,
the catalog reconciler projects a _deletion_ to Commodore (`UpdateArtifactCatalogSnapshot`
with `deleted=true`) that removes the durable catalog row, so the asset stops
showing as Ready on the very next reconcile pass (≤1h retention sweep + projection
latency). The subsequent windows — `OrphanCleanupJob` evicting node copies and the
`PurgeDeletedJob` **30-day** row/S3 purge below — are a media-plane **byte-recovery
window**, not a library-visibility grace period; the asset is already gone from the
user's library before any bytes are reclaimed. `'expired'` is only the brief
transient state between the retention deadline passing and the sweep that soft-deletes
the row.

**Explicit deletes.** `DeleteClip`, `DeleteDVR` and `DeleteVodAsset` answer once
the soft-delete commits. The object-store delete of the artifact's bytes runs in
the background after that answer (at most 8 at a time per Foghorn, each bounded to
2 minutes), so a slow or unreachable object store never delays or fails a delete
that already happened. Bytes that background delete does not free stay with the
row until `PurgeDeletedJob` frees them.

### RetentionJob

Uses `retention_until` to decide when terminal artifacts are soft-deleted.
For DVR, `retention_until` is written by `FinalizeDVR` as
`ended_at + dvr_retention_days*24h`; active DVR artifacts are invisible to
retention and are not expired based on `started_at`. The full continuous
archive model is documented in
[`docs/architecture/dvr-continuous-archive.md`](./dvr-continuous-archive.md).
For clips and VOD, Commodore resolves the retention at creation; a clip's
`expiresAt` is its own retention, limited only by the plan's cap. An unreadable
choice or plan never refuses the asset: it is created without expiry, marked
`retention_unresolved`, and settled by the retention sweep described in the
continuous-archive document. A `NULL` `retention_until` keeps the artifact, except
a failed clip or VOD without any media, which expires by age. A failed one whose
original is still held (`foghorn.artifact_has_media`: a stored object, a finished
upload, a node copy or segments) follows the customer's retention like any other.

Before an artifact with a horizon is soft-deleted, the job asks Commodore
(`ResolveMediaRetention`, 200 assets per call, grouped by tenant) until when the
customer keeps it. A later horizon is written to the artifact, and to a
recording's chapters, instead of deleting it. An unknown choice or an
unreachable Commodore leaves the artifact for the next pass. The retention sweep
corrects horizons ahead of time; this check covers a correction that has not
arrived when the horizon passes.

```sql
UPDATE foghorn.artifacts
SET status = 'deleted', updated_at = NOW(), deletion_cause = 'retention'
WHERE status IN ('completed', 'completed_partial', 'ready', 'failed')
  AND (
    (retention_until IS NOT NULL AND retention_until < NOW())
    OR
    (retention_until IS NULL AND status = 'failed' AND artifact_type <> 'dvr'
     AND NOT foghorn.artifact_has_media(artifact_hash)
     AND created_at < NOW() - make_interval(days => $retention_days))
  )
```

### OrphanCleanupJob

Detects deleted artifacts with local node copies and sends cleanup requests:

```sql
SELECT a.artifact_hash, n.node_id, n.file_path
FROM foghorn.artifacts a
JOIN foghorn.artifact_nodes n ON a.artifact_hash = n.artifact_hash
WHERE a.status = 'deleted' AND NOT n.is_orphaned
```

The periodic pass only takes deletes older than 30 minutes. A node that registers
is sent every delete it still owes at once, whatever its age, because a delete sent
to its previous connection, or one its Helmsman deferred in memory, did not survive
the reconnect. A DVR delete Helmsman defers because the recording's push is absent
from Mist's list but its absence has not converged (three spaced observations over
30 s with no segment progress) is re-run by Helmsman itself when the next
observation can count, so the files go as soon as the absence converges.

### PurgeDeletedJob

Final cleanup of deleted artifacts, and of failed ones without any media, past the
retention age, once no non-orphaned node copy remains. Runs every 24 hours.

**Fail-closed — bytes first, then the row.** The sweep is gated on the artifact
cleaner being wired: if it is absent, the job does **nothing** this cycle (it does
NOT delete rows), because an origin Foghorn that delegates storage to peer clusters
has no local S3 and still needs the federation delegate to free remote bytes.
Deleting the row while bytes remain elsewhere would strand them. S3 (or the
cross-cluster delegate) is deleted first; the DB row is hard-deleted only after that
cleanup **definitively succeeds**, so a failure leaves the row for the next cycle to
retry. Tenant identity comes from Foghorn's denormalized `artifacts.tenant_id`.

**Retention can be compared with the choice at any time.** `frameworks cluster
diagnose media-retention` lists, per cell, the media whose horizon is not the
customer's choice, whose choice is unknown, or that retention deleted against it.

**Media deleted by retention needs a confirmed choice.** `deletion_cause` says why
an artifact was deleted: `retention`, or `other` for a delete somebody asked for.
Every deletion writes it in its own transaction. Rows without one are classified from
evidence. A request left its `artifact_deleted` event, a deletion before the
horizon, a recording without a horizon that did not fail, or an aborted upload's
missing metadata; a deletion after the horizon was one by retention. A chapter takes the cause of its recording, which its chapter ID
proves. A row that nothing accounts for keeps no cause: its media stays, and the job
and `frameworks asset inspect` name it. `updated_at` of a deleted row stays the time
of the deletion. Before the bytes of a `retention` row are freed, the job
asks Commodore whether the horizon was the customer's choice and records
`purge_verdict`: `purge` frees them, `keep` holds them for a restore, and an
unanswered question is asked again on the next run. Once the catalog entry is gone,
only a horizon of thirty days after the recording ended is doubted, because that is
the substitute for a choice that could not be read. A chapter whose recording
cannot be identified stays.

**An operator can undo a deletion by retention** (`UndeleteAsset`,
`frameworks asset undelete`). The chapter rows are gone by then, but a chapter ID is
a hash of its recording, the chapter policy and its start time, so
`RecordingChapterIDs` derives every ID a recording can have and a match proves the
link. Each object is looked up first; an artifact becomes ready only while its object
has the recorded size, and one that is missing is reported for re-upload and restored
by a repeated call. An upload whose processing had failed comes back as failed, with its
original. Commodore registers the media first (`RestoreExpiredMedia`), with
the customer's current choice, then the cell restores its rows in one transaction.
Its rows stay deleted until then, so a repeated call completes an interrupted one.
Both refuse an account that is closed or being erased, and the retention sweep
leaves its assets alone. An erasure deletes held media too: it reads neither
`deletion_cause` nor `purge_verdict`.

A signed deletion is final for its authority ID. Restored media therefore gets a new
catalog ID, and its authority names the one it replaces (`supersedes_artifact_id`).
Every cell drops the replaced projection, and ignores a deletion of it that arrives
later.

```sql
SELECT a.artifact_hash, a.artifact_type, a.tenant_id, ...
FROM foghorn.artifacts a
LEFT JOIN foghorn.vod_metadata v ON v.artifact_hash = a.artifact_hash
WHERE a.artifact_type IN ('clip', 'dvr', 'vod')
  AND a.status IN ('deleted', 'failed')
  AND a.updated_at < NOW() - INTERVAL '30 days'
  AND (a.deletion_cause = 'other' OR a.purge_verdict = 'purge')
  AND NOT EXISTS (
    SELECT 1 FROM foghorn.artifact_nodes an
    WHERE an.artifact_hash = a.artifact_hash AND an.is_orphaned = false
  )
-- per row: delete S3/remote bytes via the cleaner, then DELETE the artifacts row
-- only on confirmed cleanup success.
```

## VOD Uploads

The unified artifact model also covers VOD uploads (direct file uploads, not derived from live streams):

```sql
artifact_type = 'vod'
```

**Flow (current):**

1. `createVodUpload` → Gateway → Commodore registers in `commodore.vod_assets` and calls Foghorn to create an S3 multipart upload.
2. Client uploads parts to S3 using presigned URLs.
3. `completeVodUpload` → Gateway → Commodore → Foghorn finalizes upload and updates `foghorn.artifacts` (`artifact_type='vod'`).
4. Same freeze + relay read-through model applies.

## Critical Files

### Schema & Proto

- `pkg/proto` - Clip/DVR registry RPCs
- `pkg/proto` - ClipInfo, DVRInfo, CreateClip/DVR requests (includes user_id)
- `pkg/proto` - GetArtifactStates with request_ids batch lookup
- `pkg/database/sql/schema` - clips, dvr_recordings tables
- `pkg/database/sql/schema` - artifacts (with user_id), artifact_nodes tables
- `pkg/database/sql/clickhouse` - artifact_state_current, artifact_events, storage_events tables

### Gateway (api_gateway) - GraphQL Orchestration

- `api_gateway/internal/resolvers/storage_artifacts.go` - `storageArtifactsConnection` resolver:
  one `ListStorageArtifacts` call returns the unified catalog (business + durable lifecycle) for
  every kind; a transient overlay gap-fills only `hasLocalCopy`/live progress
- `api_gateway/graph` - the unified `StorageArtifact` type (durable fields off the catalog)

### Commodore (api_control) - Business Registry + Durable Catalog

- `api_control/internal/grpc` - `ListStorageArtifacts` (unified query over own clips/
  dvr_recordings/vod_assets tables, NOT Foghorn) and `UpdateArtifactCatalogSnapshot` (the sole
  revision-guarded projection writer, called by the Foghorn reconciler)

### Periscope (api_analytics_query) - Transient Overlay Only

- `api_analytics_query/internal/grpc` - GetArtifactStates with request_ids filter (present
  full-local-node-copy `hasLocalCopy`/live progress overlay; NOT the durable lifecycle source)

### Foghorn (api_balancing) - Artifact Operations

- `api_balancing/internal/grpc` - CreateClip, StartDVR (stores user_id)
- `api_balancing/internal/handlers` - Clip/DVR lifecycle event handlers
- `api_balancing/internal/control` - SendClipPull, SendDVRStart, Helmsman communication
- `api_balancing/internal/jobs/` - Retention, orphan cleanup, purge jobs

### Signalman (api_realtime) - Real-time Events

- `api_realtime/cmd/signalman/domain_events.go` - public clip/recording/upload events onto `CHANNEL_EVENTS`
- `api_gateway/internal/resolvers/tenant_events.go` - the `tenantEvents` subscription and its filters

### Analytics Ingest (api_analytics_ingest)

- `api_analytics_ingest/internal/handlers` - processClipLifecycle, processDVRLifecycle → ClickHouse

### Frontend (website_application)

- `pkg/graphql/operations/queries/GetStorageArtifactsConnection.gql` - unified catalog query
  (all kinds) with durable lifecycle + duration + tracks
- `pkg/graphql/operations/subscriptions/TenantEvents.gql` - Real-time public events (the library
  listens with the clip, recording, and upload types)
