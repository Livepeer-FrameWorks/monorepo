# Viewer Routing (Foghorn)

This document describes how Foghorn selects edge nodes for viewer playback requests. It is a contributor reference for understanding and modifying the routing algorithm.

For operator-level documentation, see `website_docs/.../operators/architecture.mdx` (Viewer Routing section).

## Related Source Files

- Load balancer core: `api_balancing/internal/balancer`
- State management: `api_balancing/internal/state`
- HTTP handlers: `api_balancing/internal/handlers`
- gRPC server: `api_balancing/internal/grpc`
- Playback resolution: `api_balancing/internal/control`
- Edge playback grants: `api_balancing/internal/triggers/playback_grant.go`, `api_balancing/internal/control/playback_grant.go`, `api_sidecar/internal/playbackgrant`
- Geo bucketing: `api_balancing/internal/geo`
- Weight config: `api_balancing/cmd/foghorn/main.go` (`CPU_WEIGHT`, `RAM_WEIGHT`, `BANDWIDTH_WEIGHT`, `GEO_WEIGHT`)

## Request Paths

```
┌────────────────────────────────────────────────────────────────────────┐
│ GraphQL (Primary) - SDK/Player integrations                            │
│ Player → Bridge (GraphQL) → Commodore (gRPC) → Foghorn (gRPC)          │
│          resolveViewerEndpoint   ResolvePlayback   ResolveViewerEndpoint│
└────────────────────────────────────────────────────────────────────────┘

┌────────────────────────────────────────────────────────────────────────┐
│ HTTP (Direct) - CLI tools, direct URL access                           │
│ Client → Foghorn /play/{viewkey}[/{format}[/manifest]|.{format}]      │
│          Returns JSON or 307 redirect                                  │
└────────────────────────────────────────────────────────────────────────┘
```

GraphQL resolution is viewer-local only when the caller is the viewer's browser
or playback device. If an application backend calls `resolveViewerEndpoint`,
Gateway forwards the backend/proxy IP and Foghorn scores against that location.
Custom players that do not call Gateway from the viewer should use the
tenant/global/cluster playback DNS name and `/play` URL directly.

Commodore selects the resolving Foghorn from the content's owner/active-ingest
routing identity for both anonymous and authenticated viewers. A viewer's own
tenant is not the content owner and cannot choose that authority store. This is
control-plane entry routing, not edge placement: the resolving EU Foghorn can
return a prepared US edge. Viewer IP, playback token, explicit protocol and
payment context remain attached to the request through the proxy.

Gateway's viewer and ingest resolvers use the client identity stamped by trusted-proxy
middleware. If no middleware identity exists, only the direct peer is used; the resolvers
do not independently trust `X-Forwarded-For` or `X-Real-IP`. Foghorn's HTTP media handlers
use the shared proxy parser with `TRUSTED_PROXY_CIDRS` and retain that identity for the
request's geo lookup, payment settlement, and routing telemetry. IPv6 addresses are
preserved. An absent identity means unknown geography, not an invented location.

For Cloudflare traffic, the shared parser verifies the hop behind the locally trusted
proxy against Cloudflare's published IPv4 and IPv6 ranges before using
`CF-Connecting-IP`. A direct origin caller's forwarding headers remain untrusted.
The parser starts with Cloudflare's published ranges embedded in the binary and
refreshes both address families from Cloudflare's HTTPS IP API every 24 hours;
failed refreshes retain the last known good ranges and retry after an hour.
Cloudflare sets `CF-Connecting-IP` on every request it proxies, so the ranges are
consulted, and fetched, only for requests that carry it.
Caddy leaves incoming `X-Forwarded-For` untrusted, adds the direct peer, and passes
`CF-Connecting-IP` through. This lets Bridge verify the Cloudflare hop even when
Caddy is the immediate loopback peer.

The shared [media placement path](media-placement-policy.md) resolves every live
viewer and publisher request. Before listeners start, Foghorn installs the ingest
and viewer placement preparers on both the HTTP and gRPC front doors and the
final publisher and viewer admission adapters on the Mist triggers. No legacy fallback survives
alongside them: live viewer resolution runs only through
`control.ResolvePreparedLiveViewerEndpoint`, ingest resolution fails closed
without a preparer, and `PUSH_REWRITE`, `PLAY_REWRITE` and `USER_NEW` deny a
connection when no adapter is installed rather than admitting it unchecked. The
weighted scoring and `QueryStream` federation described below now serve
stored-media destination selection, node-bound source lookup, and the answers this
cell returns to peers — not live viewer or publisher selection.

The older hostname-returning Mist balancer route is gone, and the bare
`/<stream>` viewer route with it. What remains of that surface is the node-bound
source lookup (`/?source=` and the signed by-node path) and read-only
diagnostics, served by `MistSourceHandler` and `AuthorizedMistSourceHandler`
behind `RequireInternalSourceAccess`. Neither answers a viewer with a playback
destination.

The player scores only the sources returned by resolution; it never synthesizes
a Mist embed URL from a media URL. After exhausting players for the selected
format, a Gateway-backed player requests another authorized format and loads
its matching player modules. Switching from WebRTC to HLS therefore performs
placement again rather than deriving an HLS or `player.js` URL on the old node.

Stored-media origin access is checked against current signed tenant grants, not
the list of currently connected federation peers. A disconnected origin does
not revoke access to an already warm local copy. Candidate selection and cold
acquisition still use runtime availability, and removed or expired authority
still denies new playback/source opens. HTTP, gRPC and Mist source admission
enforce this separation.

On the prepared HTTP path, the manifest format is resolved before selection:
`/play/{id}/cmaf/index.mpd` requests DASH, while `cmaf/index.m3u8` requests HLS-CMAF.
WHEP remains distinct from WebSocket WebRTC. A conflicting protocol/manifest is a
client error, not permission to return another format. Public query/header geo
hints do not override the trusted client-location lookup. Tests exercise the full
HTTP billing/resolve/redirect path and authenticated Commodore-to-Foghorn proxy;
they do not establish actual-media or fleet-activation readiness.

### Authority before placement

All entry paths resolve playback identity, tenant billing/lifecycle, serving
grants, and public/JWT/webhook policy from Foghorn's verified durable media
authority before node scoring. HTTP, gRPC, `PLAY_REWRITE`, and `USER_NEW` share
the same object+tenant semantics. Once a projection is marked ready, signed
denial, tombstone, hard expiry, or missing required sealed policy material never
falls back to a central allow. A transient local read failure or inconsistent
row is not an authority decision; the request may use the connected evaluator
when it is available and otherwise returns unavailable.

How long each local input is used, and what happens while its source service
is unreachable (authority, the per-process placement pair cache, cluster
membership, remote cell observations, node evidence and ingest ownership), is
the [staleness contract](media-authority.md#staleness-contract). A viewer
request makes no Commodore, Quartermaster or Purser call while those copies are
usable.

### Edge playback grants

Mist fires `PLAY_REWRITE` for every request of an HTTP viewer: the HLS master
playlist, each variant playlist, and every segment and part, on fresh and
keep-alive connections alike. Foghorn decides the first request of a session and
the session's `USER_NEW`; the edge answers the session's later requests itself.

For a new viewer, `PLAY_REWRITE` admits and prepares the exact connected edge
before returning the runtime name. Direct edge URLs can therefore start a
cross-cell pull, including after an earlier replica ended and its pull was
cleared. Preparation uses current authority and source ownership to create a
new physical attempt; `STREAM_SOURCE` continues to refuse cleared attempts and
retired credentials. This connection creates no redirect, so its preparation's
temporary bandwidth reservation is released and normal connected-viewer
accounting applies. `USER_NEW` rechecks admission without preparing media again.

- **Grant.** When Foghorn admits a viewer on ready signed authority, it sends the
  serving edge a `PlaybackGrant` for the stream over the control stream, before
  the `PLAY_REWRITE` answer. The grant maps the requested names (playback ID,
  runtime name) to the Mist stream, carries the edge-checkable policy (public;
  JWT allowed kids, active keys, audiences and claims; allowed origins; webhook
  and connected-only policies as "Foghorn decides every new session"), the object
  and tenant authority versions, and `valid_until`, the earlier of the two
  authorities' hard validity. A revoked signing key is absent from the active
  keys. Foghorn sends it once per stream per control connection
  (`control.OfferPlaybackGrant`) and again whenever an applied authority changes
  it. Only the replica that applies an authority observes it, while any replica
  may hold the control stream of an edge with the stream's grant: the applying
  replica pushes to the edges it holds and announces the apply on the cell's
  shared state changelog (`playback_authority` entries), and every other replica
  pushes the new grant to the edges it holds. Each replica sends only over its
  own control streams. Helmsman fetches a grant itself
  (`PlaybackGrantRequest`, one per stream) after a restart, on every control
  reconnect, when an admission arrives without one, and before one expires.
  A cell with no ready signed authority for the stream issues no grant, and the
  edge keeps asking Foghorn per request.
- **Admitted sessions.** Helmsman's session table (`internal/playbackgrant`,
  memory only) keys a session by Mist's session token (`tkn`, which Mist puts on
  every playlist and segment URL), the viewer address, the Mist stream and the
  protocol. A `PLAY_REWRITE` that carries a known session's token from its
  address, for its stream and protocol, under a valid grant is answered locally,
  with Foghorn up or down. Anything else asks Foghorn: the first request (Mist
  hands out the token in its answer), another address or token, a new playback,
  which carries its own playback session that the edge has not admitted, and a
  cookie or bearer token, which the session table does not key on. A
  session ends at `USER_END`, after three idle minutes, or when its grant
  expires. On the dev stack (scenario 17) one HLS viewer's 21 requests reach
  Foghorn with one `PLAY_REWRITE`, plus the session's `USER_NEW`, instead of one
  `PLAY_REWRITE` per request.
- **New sessions.** While Foghorn can be asked, every new session is its
  decision: `PLAY_REWRITE` carries placement admission, billing, the virtual
  viewer that confirms a `/play` redirect, and analytics; `USER_NEW` carries the
  policy, placement final admission, the free-tier load gate and the tenant
  viewer cap. The edge checks a new request or session against a held,
  unexpired grant in two cases only: the trigger was never sent to Foghorn (no
  control stream within the trigger's budget, or every send failed), or Foghorn
  answered `MIST_TRIGGER_ACTION_USE_GRANT`. Foghorn sends that answer only for
  faults of its own: for `PLAY_REWRITE`, a resolver call that failed on the
  control plane while the cell's signed authority could not answer; for
  `USER_NEW`, a stream context or playback policy it could not read from the
  control plane. A trigger that reached Foghorn without an answer in time, and
  every other Foghorn error (billing authority unavailable, placement faults or
  expiry, a bandwidth store error, a starting source), is never admitted on the
  grant: Foghorn may still refuse it, and the grant checks no capacity, viewer
  cap or suspension it has not learned of. A starting source is a 503 only for
  a request the playback policy admits; one it refuses is denied (see
  [media placement policy](media-placement-policy.md)). A `PLAY_REWRITE` is answered 503,
  which players retry; a `USER_NEW` is denied by Helmsman itself (`false` with
  the reason), so Mist never falls back to the trigger's on-fail setting. Refusals (deleted or
  inactive stream, owner suspended, inactive or unpaid, placement denial, a
  protocol placement cannot serve, node egress capacity) are denials with their
  reason, never 503. A session ID that already serves another stream does not
  refuse a viewer: Mist keeps the session token in a cookie, so a viewer who
  changes streams can present it, and Foghorn then accounts the second stream
  under an ID derived from the session and the stream. On the grant, public
  streams are admitted, JWT streams on the token (signature with the grant's
  keys, allowed kid, `exp`/`nbf`, audience, claims) and origin, webhook streams
  are refused, and a stream with no grant is refused; a use-grant answer the
  grant does not admit is a 503 `PLAY_REWRITE` or a denied `USER_NEW`, and the
  action itself never reaches Mist. Foghorn sends use-grant with the reason
  `control_plane_timeout` or `control_plane_unavailable`, which Helmsman logs as
  `foghorn_reason`, and with the internal error code, so a Helmsman that
  does not know the action answers 503 as before. Sessions admitted on the grant
  are sent back to Foghorn (Mist session invalidation, which re-runs
  `USER_NEW`), spread over 30 seconds, so Foghorn accounts and re-decides them:
  after the next registration with Foghorn, and, while the control stream stays
  up, as soon as Foghorn answers one of that stream's triggers with a decision
  of its own (an admission or a refusal, not use-grant and not a retry). A
  session whose re-run is answered use-grant again stays admitted on the grant
  and waits for Foghorn's next decision on the stream, so a Foghorn that still
  cannot decide never receives one `USER_NEW` per session every 30 seconds.
  Meanwhile such sessions follow grant renewals and changes like any other
  session.
- **Changes without a herd.** A renewal is one grant per stream per edge and
  extends all its sessions. A policy change or key revocation is a new grant:
  Helmsman re-checks each held session against the facts it was admitted with
  (the JWT judged as of admission, so a policy change does not also enforce token
  expiry mid-session) and invalidates in Mist only the sessions that now fail;
  their re-run `USER_NEW` is refused on the edge. A webhook policy change, or a
  playback-auth invalidation of a webhook stream, re-asks Foghorn per session,
  spread over 30 seconds and coalesced per session; sessions keep playing until
  answered. Foghorn's `invalidate_sessions` for a stream the edge holds a grant
  for becomes one grant fetch and a local re-check instead of a `USER_NEW` for
  every session. A revoked grant (tombstone, tenant or billing denial) sends
  every session of the stream back to Mist's `USER_NEW`, refused on the edge.
  A spent prepaid balance is not a revocation: Foghorn answers the grant fetch
  with `new_sessions_blocked` set, sessions already playing keep playing on it,
  and Helmsman refuses every new session it would decide locally with "stream
  owner's prepaid balance is spent". Sessions end only when the balance reaches
  the suspension threshold, where tenant suspension's `stop_sessions` drops the
  stream's grant.
- **Restart.** While Helmsman's local trigger handler is unavailable, Mist
  reuses an existing live session's admitted requested-to-runtime stream mapping
  for that viewer's address, token and origin, with protocol binding when the
  configured session mode includes it. This requires a completed admission and
  a fresh, running session process; pending, revoked or ended sessions cannot
  use it, and a new viewer still needs a decision. A healthy handler's explicit
  denial remains authoritative. The established HLS viewer keeps reading
  playlists and segments throughout the restart.
  Helmsman rebuilds the table from Mist's live session list (session
  id, address, stream, protocol) and fetches one grant per stream. Mist's list
  has no token, so a rebuilt session binds to the first request from its address
  on its stream and protocol (a JWT stream checks the token first). Several live
  sessions from one address (viewers behind one NAT) cannot be told apart, so
  each token from that address is answered without a Mist session id; the
  answer only maps the stream name, and a token that is really a new viewer
  opens a new Mist session whose `USER_NEW` Foghorn decides.

Placement is decided when a session is admitted. A later placement revision
applies to new sessions; an established session keeps its node until it ends or
its grant is revoked, just as Mist runs `USER_NEW` once per session.

Artifact placement receives the already-resolved signed hash, origin, tenant,
and grant envelope. It does not call Commodore again for optional analytics or
catalog metadata. Runtime node availability remains Foghorn state and may
change independently of the signed business decision. See
[Media-cluster authority and autonomy](media-authority.md).

Stored-media routing filters warm/read-through candidates through signed serving
policy. If the permitted serving cell has no candidate in the coordinator's local
inventory, it prepares that destination through global placement instead of
returning a refused local edge. The selected edge's existing artifact relay reads
the bytes from their authorized storage location; serving placement does not move
the durable copy or change storage placement.

Mist's HTTP stream-info/page requests also run pre-source placement admission,
using the reported HTTP listener (`mist_html`). They are not audience sessions.
Actual media connections are admitted independently against their connector's
protocol, including Mist's `/WS` WebSocket labels. Query parameters cannot supply
listener capability evidence or turn a media connection into metadata.

Active DVR uses the recording's signed artifact ID, hash, internal name and
playback ID for viewer preparation, not the parent live-stream identity. HTTP
and gRPC read recording lifecycle from its owning cell; missing local runtime
state does not mean the recording has stopped. The bounded federation
`PrepareArtifact` request with type `dvr` returns lifecycle and recording-node
metadata only, bound to the tenant and artifact hash. It does not issue storage
URLs. Source admission still authorizes the exact recording before a selected
edge pulls it. Finalized chapters use their own VOD artifact playback IDs.

DVR source pulls keep the `dvr+` registry/credential namespace and are bound to
the active recording's unique storage owner, not a live publisher generation.
Both same-cell and cross-cell edge pulls present an attempt- and
destination-bound source credential. Origin admission rechecks tenant, recording
status and owner; warm source resolution rechecks artifact authority and renews
the accepted pull. An existing inbound pull cannot substitute for recording
authority or borrow the parent live stream's placement receipt.

The live pull that feeds a recording written on another node of the cell, and
the same-cell `/source` answer to an authenticated node, carry the credential of
that pull too, bound to the publisher's current generation (or the configured
source) and the exact destination node. The source admits it as that pull, not
as a viewer; a pull Foghorn cannot bind is sent without a credential and is
evaluated as a viewer ([federation.md](federation.md#addresses-between-media-nodes)).

HTTP DVR requests resolve the requested manifest before preparing a destination,
as live requests do. Query-carried viewer credentials remain attached to the
selected playback URL; header/cookie credentials are never converted into URLs.

Connected responses keep those two projections separate. `cluster_peers` is
health-filtered routing input; `authority_cluster_peers` contains the tenant
grants used to compare signed authority and authorize locally served stored
media. Promotion never
compares cell-local health, addresses, or object-storage endpoints as though
they were tenant policy. During a mixed-version rollout, absence of the
authority projection prevents promotion and leaves the connected path active.

## Scoring Algorithm

Foghorn ranks eligible nodes using a weighted scoring system. **Higher score = better node.**
This scorer ranks stored-media and source candidates and produces the candidate list a peer
receives from `QueryStream`. Live viewer and publisher destinations come from the placement
evaluator instead, which uses its own ordering (`pkg/placement`).

### Score Components

```go
score := cpuScore + ramScore + bwScore + geoScore + streamBonus
```

| Component    | Default Weight | Calculation                                               |
| ------------ | -------------- | --------------------------------------------------------- |
| CPU          | 500            | `WEIGHT - (cpu_pct * WEIGHT / 1000)`                      |
| RAM          | 500            | `WEIGHT - (ram_used * WEIGHT / ram_max)`                  |
| Bandwidth    | 1000           | `WEIGHT - ((up_speed + reserved_bw) * WEIGHT / bw_limit)` |
| Geo          | 1000           | `WEIGHT - (WEIGHT * normalized_distance)`                 |
| Stream bonus | +50            | If node already has the stream                            |

### Node bandwidth budgets

Quartermaster owns one durable record per node, with independent egress and ingress budgets.
The node's operator (the tenant owning its cluster), or a platform operator, can set either
budget. An unset direction is **DEFAULT: 125,000,000 bytes/s (1 Gbit/s)**. An explicit
value is **OPERATOR**. A positive whole-byte budget and an expected revision are required;
stale writes fail rather than overwriting another operator's change. Resetting a direction
restores its default. There is no cluster or tenant bandwidth ceiling. The deprecated
`Cluster.maxBandwidthMbps` is the sum of node egress budgets in decimal Mbit/s; metadata
without readable node inventory returns zero. Use nullable `Cluster.capacity` to distinguish
an unavailable capacity read from an empty cluster.

Operators can use the node page, Mac tray, GraphQL `setNodeCapacity`, MCP
`set_node_capacity`, or `frameworks edge capacity set NODE --egress-mbps 2000
--ingress-mbps 1000`. CLI values are decimal Mbit/s; `default` resets a direction.
Manifest `bandwidth_mbps` writes both directions through the API on every provision,
including an unchanged host; zero restores defaults, and a manifest without it leaves the
budget in the API alone. Token-only installation refuses the
bandwidth flag and prints the authenticated capacity command. No provisioning environment
variable controls the budget.

Foghorn composes the persisted record into ConfigSeed. Commodore requests an immediate
push after a write, report mismatches trigger a throttled repair, and Foghorn reconciles
connected nodes against Quartermaster every 60 seconds. Helmsman applies capacity-only
seeds through Mist's bandwidth command without provisioning or restarting Mist. The
configured revision and last applied revision are separate: an offline node retains its
budget, while an unknown or lagging applied revision remains visible.

Helmsman samples network interface counters: Linux sysfs, native macOS routing counters,
and Linux counters inside the Docker VM on macOS. A sample describes that node/network
namespace, not all traffic on its physical Mac. NIC measurements include protocol overhead,
S3 transfers, relays, pulled streams and Livepeer traffic, and exclude local DVR file writes.
If counters cannot be read, corrected Mist counters supply a sample marked **MIST**;
normal interface samples are marked **NIC**. Counter resets, interface changes and invalid
intervals invalidate a sample. Foghorn retains the last valid rate instead of treating a
failed poll as zero load. Node counters measure routing pressure; finalized session facts
remain the billing source.

Viewers come before uploads of finished recordings (clips and VOD, chapters included). All
such uploads on a node share one rate and four part slots. Every 1.25 seconds Helmsman
measures the node's other outgoing traffic and sets that rate to what is left below 70% of
the egress budget. The highest of the last five measurements counts, because viewers fetch
segments in bursts. The rate drops at once and rises by at most 10% of the budget per
measurement. It never falls below 2% of the budget, or 10% while the disk is above its
freeze threshold; both fit in the 15% that viewer admission leaves free. On small lines the
minimum is 300 kB/s, at most that 15%, so a part finishes before its request times out. Without readable
counters the rate is 10% of the budget. Live DVR segments, thumbnails and media indexes are
small and have deadlines, so they are not paced and count as other traffic.

The node reports these uploads as `yielding_up_speed`, a part of `up_speed` over the same
window. Foghorn subtracts it from the observed load for admission, placement and the
per-viewer estimate, and keeps the measured total for operators and analytics. An older
Helmsman sends no such part, so its whole traffic counts as load.

Every admission consumer uses `pkg/capacity`. Usable capacity is 85% of the directional
budget, rounded down to whole bytes/s. Admission requires observed load, outstanding
reservations and the new demand to fit within that usable capacity. Nodes at or below
70% committed load are preferred; nodes beyond 85% cannot admit another session. A new
viewer's demand is the stream's reported bitrate or the node's upload per viewer from a
report at most one minute old, and at most 13.75 MB/s (100 Mbit/s of media), so an upload
peak or one odd bitrate reading cannot refuse every viewer of an idle node. The
free-tier redline is also 85%. Federation sends raw directional headroom and the budget;
the receiving model applies its reserve once. CPU and RAM retain their separate eligibility
checks.

Reservations cover viewers, VOD/DVR/clip playback, ingest, configured and origin pulls,
and clip/DVR processing transfers. Recording or processing on the source node has no
transfer reservation because its local reads do not cross a network interface. A known viewer reserves the stream's top bitrate plus
10% overhead, rounded upward, with a 64 KiB/s minimum. Unknown ingest reserves 10 Mbit/s.
All replicas in a cell use an atomic Redis ledger per node and direction. Pending admissions
expire after 30 seconds; activation holds the reservation for at most 120 seconds, and a
valid report releases it only when the measurement window includes the activated traffic.
Redis failure uses each replica's memory mirror, which can oversubscribe across replicas;
recovery imports those reservations before admitting new work. Redis operations serialize per
node; unrelated nodes do not wait for one another's round trips. Settlement uses an activation-time
index to visit eligible held reservations. Reservation updates cannot create node inventory.
A pull lookup reserves ingress before tenant-cap admission and releases its own reservation if that
admission fails. Bandwidth refusal returns `offline:bandwidth_capacity` without taking a stream slot.
Viewer census failures omit audience counts while valid fresh node metrics continue to route traffic. See
[Foghorn HA](foghorn-ha.md#single-writer-vs-multi-writer-state) for the ownership fences
and ledger synchronization.

### Fleet capacity and failure tolerance

Cluster capacity is the sum of node budgets and 85% usable budgets, with a count of nodes
using defaults. Load and capacity summaries use the same fresh, healthy node population.
An aggregate alone cannot prove that the fleet survives its largest node, facility or
uplink loss. An operator may reserve additional spare capacity for that purpose; a universal
50% utilization target does not establish resilience for unequal nodes or correlated sites.

Configurable CPU/RAM reserves, emergency capacity classes, failure-domain loss simulations,
and dedicated reserve/topology alert rules remain outside this implementation. Such rules
need trustworthy source metrics, sustained thresholds, maintenance awareness and a named
receiver. Predictive processing/GPU cost remains in
[`workload-cost-model.md`](../rfcs/workload-cost-model.md); provider transit/CDN economics
remain in [`network-egress-peering.md`](../rfcs/network-egress-peering.md). Capacity limits
constrain tenant placement policy and cannot be widened by a tenant preference. Unknown
or stale observations remain uncertainty; they cannot justify spillover as proven exhaustion.

### Weight Configuration

Environment variables (defaults in parentheses):

```bash
CPU_WEIGHT=500        # CPU utilization weight
RAM_WEIGHT=500        # RAM utilization weight
BANDWIDTH_WEIGHT=1000 # Bandwidth utilization weight
GEO_WEIGHT=1000       # Geographic proximity weight
```

### Geographic Distance

Distance is normalized to [0, 1] using haversine formula:

- `distance = 0` → viewer and node are co-located → max geo score
- `distance = 1` → opposite sides of the globe → zero geo score

Geographic coordinates use H3 bucketing (resolution 5, ~253 km² cells) for privacy. See `docs/architecture/analytics-pipeline.md` for details.

#### Coordinate Sources

Public HTTP viewer coordinates come from a GeoIP MMDB lookup of the trusted client
identity (`GEOIP_MMDB_PATH`). Public `lat`/`lon` query parameters and coordinate/country
headers do not override that identity, including when a configured reverse proxy forwards
the request. Proxy trust authenticates the forwarding chain; it does not authenticate a
caller's chosen coordinates. Without a location, geo scoring is skipped.

Authenticated node-to-node source requests retain explicit coordinate hints for source
selection. Those values are bounded to finite latitude/longitude ranges. This is separate
from a public viewer asserting where they are. The gRPC path receives the viewer identity
through the authenticated Gateway/Commodore path rather than public HTTP headers.

Related source: `pkg/geoip`, `pkg/middleware/clientip.go`, and
`api_balancing/internal/handlers`.

### Stream Bonus

Nodes already serving the requested stream get a +50 bonus (configurable via `STREAM_BONUS` env var). This reduces origin fetches and improves cache efficiency.

### Score Caching

CPU and RAM scores are pre-computed on node state updates (`recomputeNodeScoresLocked`) to avoid recalculating on every request. Bandwidth and geo scores are computed at request time.

## Node Selection Flow

```go
func GetTopNodesWithScores(streamName, lat, lon, ...) ([]NodeWithScore, error) {
    // 1. Filter eligible nodes (online, not in maintenance, has stream if required)
    // 2. For each node: compute score
    // 3. Sort by score descending
    // 4. Return top N nodes
}
```

### Eligibility Filters

A node must pass all filters:

1. **Online**: Has recent heartbeat
2. **Not in maintenance**: Maintenance flag not set
3. **Capacity**: Projected directional load fits within the 85% usable budget
4. **Stream availability**: For playback, node must have the stream (or be able to pull it)

### Fallback Behavior

If no node has the stream:

- Source selection mode: Return best node for pulling from origin
- Viewer mode: Return error (stream not available)

## Playback formats

A format is one URL shape that a Mist output connector serves. Several formats
can share a connector: EBML serves `webm` and `mkv`, MP4 serves `mp4`, `fmp4`,
`3gp` and WebSocket `wsmp4`, CMAF serves `llhls`, `dash` and `mss`, and WebRTC
serves WebSocket-signalled `webrtc` and `whep`. Mist routes a request by the
connector's `url_match` and `url_prefix` and reports the session under the
connector's name.

**Registry.** `pkg/mist/formats.go` is the only place a format is named. Each
entry carries the canonical id, request aliases (`m3u8`→`hls`, `mpd`→`dash`,
`vtt`→`webvtt`, ...), the owning connector, the Mist path template or direct
scheme, the transport (http, ws, webrtc, direct), what it carries (media,
subtitle, metadata, image, page) and the true public MIME type, which can
differ from the Content-Type Mist sends. `pkg/mist/formats.json` is its export
for the player, the docs and the stack scenarios. `TestFormatRegistryExportIsCurrent`
keeps the export equal to the registry, and `make verify-playback-formats-docs`
keeps the public formats table in `builders/playback.mdx` equal to the export.

**Node catalog.** Helmsman builds a typed format catalog from Mist's
`{"capabilities": true}` answer (`mist.BuildPlaybackFormatCatalog`): one entry
per registry format the node serves, with the owning connector, the URL
template and the method's `nolive` flag.
The inputs are every enabled connector's methods, including connectors that
report their own listener, and every `url_match`/`url_prefix` path the
registry recognises. The HTTP connector's player assets, `PUSHONLY` and
`NODEFAULT` connectors, and paths the registry does not know are never
formats. A WebSocket format exists only where Mist declares a `ws` method.
Direct formats (RTMP, RTSP, TSSRT, DTSC) take their URL from the connector's
reported listener. The catalog rides on `NodeLifecycleUpdate`, on federation
placement receipts and in persisted node outputs, next to the legacy outputs
map.

**Resolver.** Placement, advertising, the prepared-endpoint binding and the
`/play` redirect resolve formats through one resolver, so a prepared URL is
always one of the advertised URLs. Mist reports which protocols a node and a
stream offer; Foghorn, the gateway and the players never decide, filter or
refuse them from their own state. So the advertised formats are the node's
catalog, whatever tracks Foghorn holds for the stream or the artifact. Mist's
own `nolive` formats are not listed for live and DVR. A requested format
resolves by exact registry lookup of its id or alias, and when the node's
catalog holds it the viewer goes to the edge, where Mist answers for the
stream. A player that chooses by itself reads Mist's per-stream source list,
`json_<stream>.js` on the edge, which names the sources that can play and their
tracks. An unknown name, or a format that none of the nodes able to serve the
viewer has in its catalog, answers 404 and never falls back to another format's
URL. For the second case the router repeats a refused census without the
format: every node that can serve in it must be unavailable for the format.
`TestOwnStreamStateNeverRemovesAFormatMistReports` asks for every format of a
real Mist catalog against missing, partial and wrong tracks. Stored artifacts
carry the requested format through placement; without one, the primary follows
the stored artifact's format through the registry, and the player page comes
last.

**Stream tracks.** `StreamState.Tracks` is derived from the per-node instances:
the list of the original in this cell, else that of a relay that still has its
upstream. Each instance holds its own list as long as its copy. A copy whose
upstream ended loses its media tracks one by one and keeps its metadata tracks,
so its last lists never describe the stream. The viewer bandwidth estimate, the
transcode job's source frame rates and the status page read it.

**Admission.** A viewer session is admitted when the connector that reported
it owns the requested format and the node offers that format. Viewer detection
uses the registry's media path patterns, so `.f4m`, `/dynamic/`, `.3gp`,
`.fmp4` and `.mjpg` requests count as viewers and player assets do not.

**Version skew.** A node whose Helmsman predates the catalog sends only the
legacy outputs map. `pkg/mist/legacy_outputs.go` converts it with the old alias
rules, so those nodes behave as before and fail closed for formats they never
reported. Receipts carry both fields; a coordinator uses the catalog when
present.

**Stack proof.** `scripts/stack/scenarios/73-progressive-playback.sh` checks
live, DVR, a stored clip and an uploaded VoD through both cells. Every source in
Mist's `json_<stream>.js`, plus the `url_match` aliases of the listed
connectors, must be advertised and play; any other HTTP format the
node advertises must still be handed to the edge. Media formats are probed and a
frame decoded, subtitle and metadata formats are checked for content,
WebSocket formats are upgraded to their first frame, and direct formats are
probed over RTMP, RTSP and SRT. VoD DASH must keep a sane timeline when the
audio starts after the video.
`scripts/stack/scenarios/135-ended-copy-explicit-formats.sh` asks the cell
without the publisher for explicit formats from the first live moment, after its
copy ended, and through a publisher reconnect.

## npm_player Integration

The player SDK uses Gateway GraphQL to resolve endpoints from the viewer's browser:

```graphql
query ResolveViewer($contentId: String!) {
  resolveViewerEndpoint(contentId: $contentId) {
    primary {
      nodeId
      baseUrl
      protocol
      url
      outputs
    }
    fallbacks {
      nodeId
      baseUrl
      protocol
      url
      outputs
    }
    metadata {
      contentType
      contentId
      status
      isLive
    }
  }
}
```

Implementation: `npm_player/packages/core/src/core`

### Response Shape

```typescript
interface ViewerEndpoint {
  primary: NodeEndpoint; // Best node
  fallbacks: NodeEndpoint[]; // Backup nodes (up to 4)
  outputs: ProtocolOutputs; // URLs for each protocol
}
```

The player:

1. Receives endpoint list from Gateway
2. Selects best protocol using its own scoring (`npm_player/packages/core/src/core`)
3. Falls back to next node/protocol on failure

## Cross-Cluster Routing

When a local cluster doesn't have the requested content, Foghorn checks peer clusters before returning an error. This extends the single-cluster scoring with a two-phase remote lookup. It backs stored-media resolution, node-bound source lookup, and the candidates this cell returns to a querying peer. A live viewer's cross-cell destination comes from placement's own destination discovery, which observes peer cells directly rather than through this lookup.

Stream-specific advertisements also provide a warm registry view. Every five seconds,
the sender reports each node's native Mist buffer state, independent media playability,
and original-versus-replicated input status. `FULL`, `DRY`, and `RECOVER` are playable
Mist states; `DRY` means a booted buffer has a health issue (for example, a valid
video-only stream reporting `HLSnoaudio!`), not that the stream is empty. Routing gates
on playability while diagnostics retain the native state. Confirmed push publishers include
their generation/revision, and each edge identifies its virtual media cluster independently
of the sending Foghorn cell. Both receive directions preserve these fields and RAM metrics
through a shared projection. Old peers without generation fields remain unbound. This warm
view is not a reservation or a policy capability; source admission still rechecks the publisher.

### Phase 1: Federated Locations (Cheap)

Peers push `StreamAdvertisement` every 5 seconds, and the StreamRegistry files each
one as a federated `Location` keyed by the sending control cell. That directory says
which cells hold a stream and on which edges, so Foghorn picks a candidate peer
without a per-request RPC. Every federated edge is gated on advertisement freshness,
so a cell that stops advertising disappears rather than going stale.

### Phase 2: QueryStream RPC (On Demand)

Foghorn confirms a candidate by sending `QueryStream` to that peer's
FoghornFederation service. On cold start, when no advertisement has arrived yet but
peers exist, Foghorn fans out `QueryStream` directly. The peer scores its local nodes
(using the same weight algorithm) and returns `EdgeCandidate` entries with DTSC URLs,
capacity data, and `IsOrigin` flags.

### Remote Edge Scoring

Remote candidate scoring applies CPU, RAM, bandwidth and viewer-distance weights. A
candidate receives no penalty for belonging to another Foghorn or cluster, and a
positive score is not discarded merely because it is below 200. With otherwise
equivalent facts, a US edge is geographically local to a US viewer even when an EU
Foghorn handles the request.

There is no separate remote scorer. The peer answering `QueryStream` runs its own
ordinary local scorer over its own nodes, against each node's native bandwidth
limit, and returns the result. Symmetric discovery, comparable capacity scoring and
exact-destination preparation are properties of the
[media placement path](media-placement-policy.md), which live routing uses instead
of this scorer. There a destination that cannot be prepared sends the viewer to
the next best candidate, and a remote cell is reached through any of its healthy
Foghorn replicas.

### Decision: Always Origin-Pull

A viewer receives the destination selected by global serving policy, which may
belong to a different cluster from the Foghorn resolving the request. With the
viewer's coordinates, distance decides locality. Without them (VPN, private
address, GeoIP miss), the cell that received the request stands in for the
viewer's location: geo-DNS already sent the viewer to a nearby cell, and the
viewer leaves it only when none of its nodes is inside the load bound. Within
that locality a node holding the stream serves before one that must pull it
(see [media placement ordering](media-placement-policy.md#policy-semantics)).
For a live source on another edge, placement arranges the DTSC origin pull into
the selected serving edge; the browser connects to that edge, not the ingest
node. Stored media uses the selected destination's artifact relay instead of an
arranged live-origin pull.

### Burst reservations

The destination cell reserves every live viewer it prepares: the prepared node
carries the viewer's estimated bandwidth as a pending viewer, keyed by the
preparation's attempt ID, which is the playback session. Every resolved playback,
of any object, carries its session on all its URLs as Mist's session token
(`tkn`); Mist copies it into every manifest and segment URL and bundles the
viewer's connections under it. The viewer's `PLAY_REWRITE` in the node's cell
activates the reservation; an unused one lapses with the pending-viewer timeout.
Primary and fallback URLs share the playback ID; each serving node correlates that ID separately and
admits its own bandwidth. A refused `USER_NEW` abandons the unconfirmed playback intent without
ending an existing admitted Mist connection.
A session the cell holds no reservation for is still its own viewer, so players
behind one address are counted apart. A viewer JWT travels next to it as
`fwjwt`, because Mist reads a `jwt` parameter as its session token. The cell shares these reservations through Redis. A cross-cell coordinator sees
them on its next observation, and power of two choices spreads decisions made
from the same lagged telemetry. The destination rechecks capacity atomically
when it admits the reservation.

See `docs/architecture/stream-replication-topology.md` for the full origin-pull lifecycle and loop prevention.

### Related Source Files

- Placement destination discovery: `api_balancing/internal/federation` (`placement_*_paths.go`)
- Federated stream directory: `api_balancing/internal/control` (`StreamRegistry`, `UpsertFederatedSource`)
- Federation client: `api_balancing/internal/federation` (`QueryStream` RPC)
- Origin-pull arrangement: `api_balancing/internal/federation` (`ArrangeOriginPull`)

## Routing Events (Analytics)

Every routing decision emits a `load_balancing` event to Kafka:

```go
// api_balancing/internal/handlers.RoutingEvent, converted to ipcpb.LoadBalancingData
type RoutingEvent struct {
    StreamName        string
    SelectedNode      string
    Score             uint64
    ClientLatitude    float64  // H3 centroid
    ClientLongitude   float64  // H3 centroid
    NodeLatitude      float64
    NodeLongitude     float64
    Status            string   // see below
    DurationMs        float32  // Decision latency
    ClusterID         string   // Emitting cluster context
    SelectedClusterID string   // Authenticated cluster of SelectedNode
    ControlCellID     string   // Foghorn/media-authority cell
    OriginClusterID   string   // Stream origin when known — a MEDIA cluster, never a cell
    RemoteClusterID   string   // Set on cross-cluster DTSC source resolution, not on viewer routing
}
```

Emitted `Status` values: `success`, `redirect` (intra-cluster, to a local node),
`failed`, `pull_federated`, `remote_source`, `pull_upstream`, `active_replication`.
`RemoteClusterID` is set only on `pull_federated` and `remote_source` — both are
Mist DTSC source resolution, not a viewer request, and neither is a redirect to
another cluster.

Stored in: `periscope.routing_decisions` (ClickHouse)

Tenant routing analytics require `stream_tenant_id` to equal the authenticated content tenant. If
stream ownership enrichment is missing, the row is excluded rather than falling back to the
infrastructure-owner `tenant_id`; this deliberately trades partial retained coverage for isolation.
Unattributed decisions expire under the routing table's 90-day TTL and are not backfilled because
routing decisions are temporary diagnostic telemetry rather than durable delivery facts.

`SelectedClusterID` is the placement answer: it identifies the cluster containing the node returned to the viewer. It is derived from authenticated node state, not from the Foghorn process. `OriginClusterID` answers where the content came from, while `ControlCellID` answers which control plane made the decision. `RemoteClusterID` records a cross-cluster target during federation. These fields are deliberately independent; missing values remain empty rather than being copied from one another.

## Ingest Routing

Publishers are routed by the same scorer, through a separate front door.

|                   | Viewers                                           | Publishers                         |
| ----------------- | ------------------------------------------------- | ---------------------------------- |
| Entry point       | `GET /play/{viewKey}`                             | `GET`/`POST` `/ingest/{streamKey}` |
| Capability filter | `edge`                                            | `ingest`                           |
| Redirect          | 307 per protocol                                  | 307 to WHIP (`POST` only)          |
| Fallback path     | cross-cluster origin-pull (never a peer redirect) | geo-DNS `edge-ingest` name         |

Both resolve in `api_balancing/internal/control` (`ResolvePreparedLiveViewerEndpoint` and
`ResolveIngestEndpoints`) and filter candidates by capability. Ingest then
keeps candidates inside the cluster-peer envelope Commodore returned with the
resolve — the same envelope playback authorizes cross-cluster candidates
against. It is Quartermaster's cluster↔tenant grant already narrowed by the
tenant's plan classes and by cluster health, so neither side re-derives
entitlement. `NodeState.TenantID` is ownership metadata, not routing authority.

One physical Foghorn serves many virtual media clusters and accepts any valid
stream key, so nothing about the listener, the hostname, or its own
`CLUSTER_ID` bounds the candidate set. It names no cluster on the resolve.

Resolved ingest URLs come from that node's current Mist listener report. RTMP/SRT
keep the reported ports and public overrides; WHIP and MKV (the EBML output's
`.mkv` push path) use the node's public HTTP origin; Foghorn's fleet-wide port settings
do not manufacture node-specific endpoints. Missing protocols remain absent.
WHIP POST filters for a usable WHIP endpoint before truncating candidates, so
nearby RTMP-only nodes cannot hide an available WHIP node farther down the ranking.
Listener reports expire after 30 seconds independently of heartbeats and capacity
metrics. A successful empty report withdraws previously advertised listeners.

Mist's flat metrics omit connectors whose URLs exist only in
`capabilities.connectors.*.methods`. Helmsman reads the enabled protocol
configuration and capabilities alongside each listener report, then projects
these methods onto the observed HTTP listener. The report carries public URLs,
not the configuration backup or API credentials. Disabled connectors and missing
HTTP dependencies cannot add methods; a failed inventory read contributes only
the flat listener report, without retaining old method capabilities.

HTTP progressive MP4 and WebSocket MP4 are distinct formats. Foghorn uses the
same format catalog for placement, endpoint responses and final playback
admission (see [Playback formats](#playback-formats)). An HTTP hostname alone
does not imply any format, and an explicit format request cannot fall back to
another format's URL.

DTSC preserves the recording's explicit Unix clock when relaying active DVR.
The destination uses that clock for `startunix` and `stopunix`; host boot time
provides a fallback only for sources without an explicit UTC mapping.

Mist can advertise WebRTC with its UDP port in a `ws` URL. WHIP signalling uses
the separately reported HTTP listener, including its public host, port and proxy
prefix. Helmsman configures its single managed HTTP `pubaddr` as a scalar because
Mist's metrics reporter serializes array-form public addresses into malformed URLs.
Protocol reconciliation repairs this form while preserving unrelated listener settings.
`MIST_CONTRACT_IMAGE=<immutable-image-id> make verify-mist-protocols` exercises this
contract on an isolated Mist container with nonstandard ports and listener withdrawal.

A live ingest claim is the one thing that narrows it: while a publisher holds
the stream, `active_ingest_cluster_id` pins reconnects to the cluster already
ingesting, because `PUSH_REWRITE` would refuse anywhere else as
`DUPLICATE_INGEST`.

Ready signed ingest authority does not replace that steady-state placement
lookup. The HTTP and gRPC ingest front doors first request the connected live
claim; only when it is unavailable do they use the signed projection and pin to
the bundle's deterministic outage-owner cluster. Thus a healthy claim in
cluster B wins over an older origin/outage owner in cluster A, while a media
cell can still route an encoder during a control-plane outage.

Tenant stream capacity is enforced in the same PostgreSQL transaction that
creates the durable ingest session. All admissions take a tenant advisory lock;
capped admissions count open push sessions and distinct open direct-pull streams,
including pending dials, and insert only when a slot remains. A pull's node-bound
`/source` request admits before it returns the upstream URI. Relay destinations
skip this upstream admission. Ending the last pull row releases that stream's
slot. Valkey loss therefore cannot revoke a valid publisher or admit a second
publisher from a torn lease.

An ingest node that loses its control connection keeps its sessions; control
loss is not evidence that the publisher stopped. The session ends only on
evidence. One case is a publisher for the same stream admitted on another node
while the old node has no `conn_owner` on any replica. That admission
supersedes the old session in the same transaction (`superseded_by_new_node`)
and replaces it one for one in the tenant count. A confirmed old session also
gets its analytics `stream_end` from that transaction, since its node may never
send one ([finalized-fact-tables.md](finalized-fact-tables.md)). The other cases are the
publisher's close, `STREAM_END`, Helmsman's runtime-absence report, the
node's re-registration inventory (below), or the lost-node window. While the
old node is connected, or its presence cannot be read, a second publisher on
another node is `DUPLICATE_INGEST`. On the same node it is `DUPLICATE_INGEST`
while the first one delivers media; Helmsman ends one that delivers nothing
([Silent publishers](publisher-admission.md#silent-publishers)).

The lost-node window bounds a session whose node never comes back. One Foghorn
replica per cell, the holder of the `ingest-node-lost` Valkey lease, runs the
check every 30 seconds. It keeps a clock per node that has open sessions and no
`conn_owner` on any replica. Evidence of life restarts that clock: the node
registering again, or a connected edge in the cell reporting a live pulled copy
of one of the node's streams (a replicated instance with an input or a playable
buffer, reported within the last minute). With one publisher per stream, such a
copy can only be fed by that node. After a fixed 5 minutes with neither, each
of the node's sessions ends as `node_lost` through the offline path: the source
projection is withdrawn, `stream.idle` is emitted, the DVR stop is claimed, and
the tenant stream slot is freed. The ending runs under the node retirement
guard, so a node registering at that moment either keeps its sessions or
registers after they ended. Each end is logged with the node, stream,
generation and absence duration. The window is a constant. A lease handover
starts the clocks again, which can only postpone an end.

The takeover can be admitted only after Commodore's 30-second placement lease
lapses. Renewal is sharded by control-connection ownership, so nobody renews an
unreachable node's claim. Until the lease lapses, Commodore rejects the
newcomer's claim.

A session minted by an admission that never confirmed its source projection
stays `pending`. It can still become active only while Mist may deliver the
same PUSH_REWRITE again: Mist retries a blocking trigger five times, five
seconds each, all with one trigger UUID (`mist.BlockingTriggerLifetime`,
25.5 s, which is Foghorn's `IngestAdmissionWindow`). Past that window Mist
never received an answer and refused the push, which happens when the mint
commits after the admission's own deadline. Renewal therefore re-asserts a
pending session's claim only inside the window, and a connector on the same
node that meets such a lapsed session, at the Commodore claim or at the mint,
ends it as `admission_lapsed` under the stream lock, releases its claim by
token, and is admitted. A pending session still inside the window keeps the
stream, and a newcomer on another node follows the takeover rules above. The
never-projected reaper ends whatever is left after two minutes; its claim has
already lapsed by then.

An admission can also commit, pending or confirmed, after Helmsman stopped
waiting for it: the answer arrived after Helmsman's 4-second wait, the control
stream dropped after Foghorn committed, or Helmsman could not persist the
accepted generation. Helmsman then answers Mist with a 503 and Mist refuses the
publisher. Helmsman reports every PUSH_REWRITE it forwarded and then answered
without an accept, except Foghorn's own business denials, as a durable
`INGEST_ADMISSION_ABANDONED` trigger carrying the trigger UUID and connector
PID. When Mist's request was already gone, Mist may deliver the same execution
again, so the report waits for `mist.BlockingTriggerLifetime` and is dropped if
an accept for that execution reached Mist. Foghorn records the abandonment for
(node, trigger UUID) under that execution's advisory lock, which the mint also
takes first, so a later mint of the execution is refused as already ended and
every session it already minted ends as `admission_abandoned` through the
offline path: `stream.idle`, DVR stop, offline effects with the offline
broadcast, and the end of claim renewal. An admission still running for an
ended session fails its confirmation and is denied. Records are purged with the
close tombstones.

On registration, Helmsman lists the publisher generations in its persisted
generation store (`Register.live_ingest_generations`). Foghorn then settles
that node's sessions:

- Listed sessions continue unchanged.
- Sessions projected before the registration but not listed end through the
  offline path (`absent_on_reregister`).
- A listed generation that another node has taken over gets a `DrainStream`
  fenced on that exact generation, so the node stops the input it no longer
  owns.
- A listed generation that ended as `node_lost` gets the same drain, even with
  no successor. Its `stream.idle` and DVR stop are already out, so the old row is
  not reopened. The encoder's reconnect is a new PUSH_REWRITE with a new
  generation, DVR and `stream.live`.
- A listed generation that ended on its own evidence (close, `STREAM_END`,
  runtime absence) with no successor is left to Helmsman's runtime
  reconciliation for 90 seconds. If the node still lists it after that, its
  publisher is still connected, and it gets the same drain. Heartbeat
  inventories apply this rule too, so it does not wait for a registration.

A stop, a stream block, a key rotation and an account suspension do not wait
those 90 seconds. Besides the open session they send the same drain for the
sessions that ended in the last 15 minutes, and Helmsman stops the publisher
only while it still holds that exact generation. Commodore keeps the release
time of a publisher claim for this: a stop without a claim that was released
within that window goes to every cell that held the stream, and never touches an
open session.

Late triggers from an ended generation change nothing. The old node's WAL can
still deliver its `PUSH_INPUT_CLOSE`, `STREAM_END` or runtime-absence report
after a takeover, a same-node successor, or `node_lost`. The close and the
runtime-absence report match only the exact connector PID or generation. The
`STREAM_END` reaper is node-scoped and ends only a generation whose first
playable `STREAM_BUFFER` carries a Mist event time strictly before the
`STREAM_END` event. Mist's controller fires `STREAM_END` when the last session
of the stream's lifetime times out, which can be tens of seconds after the
buffer ended, so a reconnect admitted in that interval starts before the event
while its connector has no Mist session yet. A start-time fence would end that
live publisher; the playable-time fence leaves it, and any generation that was
never playable, to its close or to runtime-absence reconciliation. The offline backstop
is suppressed while any session of the stream is open. None of them ends the
successor or emits a second `stream.idle`.

Helmsman orders each runtime's triggers the way a Kafka partition orders one
key. Ending triggers go through its durable WAL, while PUSH_REWRITE is forwarded
synchronously. Helmsman remembers, with the persisted generation record, which
runtime each stream key (as a digest) was admitted into. Before forwarding a
PUSH_REWRITE, it delivers that runtime's pending `PUSH_INPUT_CLOSE` and
`STREAM_END` entries ahead of the rest of the WAL and waits for Foghorn's
acknowledgements. Without this, a reconnect on the same node could reach Foghorn
before the old connection's close and be refused as a duplicate. The wait uses
the PUSH_REWRITE budget. If the entries are still undelivered, Foghorn is
unreachable, and the PUSH_REWRITE fails with 503 and a logged reason. Other
runtimes' admissions are not delayed.

A registration without `live_ingest_generations_reported` (an older sidecar or
an unreadable store) proves nothing, and no session ends because of it.

Viewers during such a partition: the source projection stays active, so live
placement classifies the unreachable owner as a starting source, not an offline
one. The owner node fails the placement-presence checks (healthy node, fresh
heartbeat, fresh stream observation). HTTP `/play` answers `503 STREAM_STARTING`
with `Retry-After: 1`, and gRPC answers `Unavailable` with the stream-starting
reason and a one-second retry. `404 STREAM_OFFLINE` appears only after an offline
effect withdraws the source.

A viewer can still reach preparation in the moments after a publisher ends,
before the withdrawal reaches every cell. The source cell then refuses the
origin pull with `source node is not serving this stream`. That refusal is the
offline state on every path: the destination cell answers its `PreparePlacement`
with `FailedPrecondition` carrying the `STREAM_OFFLINE` reason, the router stops
trying other destinations (they share the source), and the viewer gets
`404 STREAM_OFFLINE` over HTTP or `FailedPrecondition` over gRPC, never
`Unavailable`. The HTTP `404 STREAM_OFFLINE` carries `Retry-After: 2` and
`Cache-Control: max-age=2`, so players and CDNs polling an offline stream (often
once per segment request) ask about once every two seconds. Foghorn logs one
`Live viewer resolve refused: no present publisher` line per stream per minute
and counts every refusal in `foghorn_live_viewer_no_publisher_total`.

Viewer capacity remains an atomic member lease in shared Valkey. Its identity
prefers Mist's stable connection ID; Foghorn durably maps
`(node_id, session_id)` to that capacity ID so `USER_END` may arrive on another
replica or after a restart. Helmsman's authoritative ten-second client
inventory renews live viewer leases. Exact close releases promptly; missed
closes converge by lease expiry, and runtime reconciliation never deletes
members from a process-local partial view.

The `USER_NEW` hook checks policy before reserving viewer capacity, including cached public
playback, and denies when no admission adapter is installed. Its deadline-aware reservation checks
the coordination engine clock before mutating or renewing capacity; local reservations check under
the capacity lock. A successful reservation consumes the placement decision at that boundary. The
adapter derives object identity, source generation, protocol and geography server-side; it does not
treat a client URL as policy or source authority. Dispatch to the push, configured-input or
artifact source reader follows the signed object kind and ingest mode, so a runtime stream name
cannot select a different path; see [media placement policy](media-placement-policy.md) for the
per-kind checks and the attestation barrier that gates policy issuance.

Two things differ:

- **Only WHIP can be redirected.** RTMP and SRT have no redirect mechanism, so
  those protocols fall back to the geo-DNS `edge-ingest` name, which steers on
  location alone. The JSON `GET` form exists so encoder tooling can still read a
  load-aware URL.
- **Resolution never claims placement.** Admission goes through Commodore's
  `ResolveStreamContext`, not `ValidateStreamKey`: the latter writes
  `active_ingest_cluster_id` under a 30-second lease and rejects other clusters
  with `DUPLICATE_INGEST`. A `GET` resolve or an abandoned WHIP attempt must not
  lock out the cluster that actually ingests. `PUSH_REWRITE` stays the
  enforcement gate and the only path that arbitrates contention for a claim,
  and still applies the gates the front door deliberately skips (free-tier load
  admission, per-tenant stream caps, duplicate-ingest detection). Placement is
  afterwards re-asserted from Foghorn's live source-presence, under the same
  contention rule, for as long as the publisher stays connected.

Ingest decisions emit `ingest_resolve` routing events to the same
`periscope.routing_decisions` table.

## Modifying the Algorithm

### Adding a new weight

1. Add env var + weight field in `api_balancing/cmd/foghorn`
2. Pass to `StreamStateManager` in state initialization
3. Add to score calculation in the balancer module.

### Changing eligibility filters

Edit `GetTopNodesWithScores` in `api_balancing/internal/balancer`.

### Adding node metadata

1. Add field to `NodeState` in the stream-state module.
2. Populate from Helmsman heartbeats (in `api_balancing/internal/triggers`)
3. Use in scoring or filtering as needed
