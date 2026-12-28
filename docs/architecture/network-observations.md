# External network observations

FrameWorks publishes public Livepeer inventory, discovery, quotes and real transcoding
performance through the Livepeer tab at `/network?view=livepeer` on the marketing site
and web application. The default FrameWorks tab keeps infrastructure topology visible.
Bridge exposes the
same projection as the anonymous GraphQL query `livepeerNetwork`. The source is FrameWorks gateways and
trusted external probers. This does not use Livepeer Studio's performance API.

These platform changes target `v0.3.13` and require CLI `v0.3.13` or later.
Existing clusters apply the `v0.3.13` ClickHouse expand migration. The new observer
database is initialized from its baseline by the release's database bootstrap.

## Ownership

`api_network_observer` contains two Go commands:

| Component                 | Responsibility                                                                                                         | State                                                                                       |
| ------------------------- | ---------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------- |
| `network-observer`        | Read the contract catalog, combine DNS results, schedule endpoint checks, ingest observations, publish candidate hints | Its own tenant-scoped PostgreSQL database; HTTP 18024                                       |
| `network-prober`          | Resolve the complete catalog locally, execute assigned direct-IP discovery RPCs, durably report results                | Private bounded local spool; health HTTP 18025                                              |
| Livepeer gateway          | Report actual discovery sockets, current state, selection decisions, attempts and final segment outcomes               | Private bounded local spool; its existing discovery/pools/Redis caches remain authoritative |
| Decklog / Periscope       | Commit observations to Kafka; retain deduplicated history and bucket snapshots; serve analytics                        | Existing analytics services and ClickHouse                                                  |
| Bridge / shared dashboard | Enforce publication and operator access; render inventory and regional comparisons                                     | Server-owned publication scopes                                                             |

The previous Hodler functions are absorbed by the coordinator's catalog adapter and
scheduler. The external prober command replaces the discovery/reporting functions of
OrchestratorAvailability. Neither legacy repository is changed or redirected by this
feature. Install the new external command manually; it is not a managed Edge node and
requires no FrameWorks CLI enrollment. Managed selfhosted workers remain attached to
Foghorn and are not inserted into the onchain catalog.

The coordinator is one service per platform, declared in the cluster manifest
(`network-observer`, or the `network-observations` service-selection profile). It is not
added to clusters that run gateways by default: a platform has one coordinator in the
aggregator region, with its own database, and publishing Livepeer observations is a
platform decision, so a self-hosted platform opts out by not declaring it. Enabling it
needs only that declaration, its database entry and the generated
`NETWORK_OBSERVER_SECRET`; provisioning derives the chain Controller, namespace, tenant,
mesh address and Bridge configuration. Native and Docker deployments use the standard
platform artifact lifecycle and gate `v0.3.13` readiness on `/ready`. Declare
`network_observer` in the managed SQL database inventory; the existing release bootstrap
initializes its owned baseline and runtime role. The coordinator binds aggregator Kafka
and consumes local and source-prefixed mirrored analytics topics, so gateways in every
configured region contribute inventory. Its Decklog dependency also resolves in the
aggregator region.

Readiness on `/ready` answers 200 only while the database answers, the contract
catalog has refreshed, and the gateway consumer group is joined with assigned partitions
whose lag is consumed; the JSON body lists each failing reason. The windows derive from
the catalog refresh interval: a startup grace of one interval plus the two-minute refresh
timeout, catalog staleness after two intervals plus that timeout (one failed refresh is
tolerated), and two intervals for a failed group sample, a rebalance without partitions or
a lag without committed progress.

The coordinator has no public hostname. Bridge reads inventory over the WireGuard mesh
from `network-observer.<aggregator-region>.internal` on a second, internal-CA HTTPS
listener, verifying the leaf as `network-observer.internal`; the plain listener serves
health probes. Provisioning binds both listeners only to loopback and the host's WireGuard
address (`BIND_ADDRS` natively, the published ports in Docker), with
FreeBind so the observer starts before the mesh interface exists; the LAN and public
interfaces do not answer. The coordinator registers with Quartermaster so the runtime mesh DNS lists
it, and the CLI-rendered Privateer seeds resolve and peer the alias on Bridge hosts.
External probers call Bridge's public `/network-observer/v1/work` and
`/network-observer/v1/observations` relay. Bridge passes the prober's bearer secret
through for the coordinator to verify, and replaces `X-Forwarded-For` with the address
it resolved. The coordinator trusts that header only from Bridge hosts' mesh addresses.

Linux prober release archives include the standalone installer, systemd unit and
example environment. They can be installed without a repository checkout. The
installer validates the private configuration and discovery identity before changing
the host. Successful coordinator connectivity alone does not prove discovery admission.

The legacy scripts demonstrate a working Ethereum-authenticated discovery path; their
data model and implementation are not compatibility requirements. The replacement reads
the contract directly instead of relying on the legacy subgraph, attributes measurements
to the socket actually checked, and keeps regional samples instead of extrapolating
continuous uptime between checks. Livepeer Studio scores, the legacy JSON/Prometheus
shape and ENS enrichment are not carried over. The separate old dashboard is outside
this migration.

Inventory, assignments and observer contracts are provider neutral. Livepeer contract
and discovery protocol details live in `internal/providers/livepeer`. Additional
providers can implement catalog/check adapters; their workload and pricing units must
remain separate. This version records transcoding only, with no synthetic paid work.

## Discovery and instance identity

The production adapter verifies chain ID 42161 and reads BondingManager, RoundsManager
and ServiceRegistry through the configured controller at a fixed block. A failed refresh
preserves the last catalog.

Each refresh also reads every pool member's economics at that block and stores them on
the resource document (`economics`): `transcoderTotalStake` as `total_stake` (LPT base
units, decimal string), `getTranscoder`'s `rewardCut` and `feeShare` as
`reward_cut_ppm` and `fee_share_ppm` (parts per million, Livepeer's `PERC_DIVISOR`) and
its `lastRewardRound`, `RoundsManager.currentRound` as `current_round`, and the `block`.
Reward cut is the share of inflationary rewards the orchestrator keeps; fee share is the
share of fees it passes to delegators. Active-set membership is the resource's `active`
(`isActiveTranscoder`). Advertised resources of the same identity carry the same values.
An identity outside the current pool, or one never read, has no `economics` field: the
values are unknown, never zero. A malformed or out-of-range value (a cut above one
million) fails the refresh rather than publishing a partial catalog. The pool walk is
sequential; the per-member reads run eight at a time at the same block. Production and staging observations have distinct namespaces.
Every healthy prober resolves the complete active catalog every five minutes. The
coordinator unions answers across regions; one hostname can have several IPs even in
one region. DNS resolution and assigned discovery RPCs run independently.

An endpoint combines provider, network, environment, onchain identity, URI authority
and IP. A successful discovery check must verify the orchestrator identity and the
actual connected socket IP. The identity is the ticket recipient the response names, or
its `address` when it names no recipient: an orchestrator can run its nodes with a wallet
of their own, and `address` is then that wallet while the recipient is the registered
address that holds the stake and is paid. Gateways report orchestrators under the same
identity. Discovery responses are unsigned, so a match shows that the endpoint at the
cataloged URI claims the identity, not that it holds the identity's key. Direct-IP dialing preserves the original hostname for
RPC authority and TLS. A shared proxy IP is an observed endpoint, not proof of a
physical GPU worker. Gateway discovery contributes only the socket it actually dialed;
DNS siblings do not receive credit for its success.

External probes require a pinned public IP. Private, loopback, link-local and
other non-public destinations are rejected before dialing through the shared
destination policy. These policy rejections are not orchestrator failures.

Discovery uses the broadcaster's Ethereum address and a signature matching go-livepeer:
sign `accounts.TextHash(crypto.Keccak256([]byte(address.Hex())))` with the wallet key,
using the checksummed address representation. The prober receives only the address and
signature; it does not need the private key or sign transactions. Existing valid pairs
can be reused. An optional offline `sign-discovery` command uses go-ethereum's signing
and keystore libraries. The small discovery protobuf projection preserves go-livepeer's
wire field numbers without importing its media/server runtime.

Standard orchestrators can reject discovery for insufficient broadcaster sender reserve,
invalid authentication or capacity. These admission responses are retained as distinct
observations and do not count as qualifying endpoint downtime. No synthetic transcodes
are submitted. A successful configuration check proves signature validity, not remote
admission; provisioning needs an actual successful discovery check as well.

The scheduler uses endpoint and prober geolocation when available: assign the nearest
healthy prober and add the second if its distance is no more than twice the nearest's.
There is no fixed kilometer exclusion. A distant nearest prober still gives coverage,
with its region exposed in comparisons. Unknown geography gets one healthy fallback
prober, stays in the inventory and receives no invented map coordinates. Prober source
IP comes from the connection; forwarded addresses are honored only through explicitly
trusted ingress CIDRs. Optional configured locations can override lookup.

Prober work polls refresh derived geography from the current source IP lookup.
Newer endpoint observations refresh their derived geography as well. A lookup
miss for an unchanged address preserves a previously known location; replaying
an older endpoint observation does not replace current geography or history.

Checks normally run every minute. Completed qualifying failure cycles back off through
2, 4, 8 and 15 minutes; healthy success resets the cadence. Active, discoverable
orchestrators keep receiving tests. Missing, unhealthy or unattributable reports do not
count as orchestrator failures. Any recent attributable success from a healthy observer
makes the endpoint up; a complete assigned failure cycle means unavailable from the
checked locations. A bad path from one region does not establish global poor performance.

While no prober is polling, the gateways' own checks decide. A gateway polls every
orchestrator about every 25 minutes, so its latest check counts for one hour: one success
makes the endpoint up, and it is unavailable when the latest check of every gateway that
checked it failed at the endpoint.

## Performance and stream impact

Discovery latency, submission-to-response time, response headers/body time, source
segment duration, profiles, attempts, retries, fallbacks, final failure and deadline
misses are separate facts. End-to-end response duration is not a GPU compute time.
Comparisons retain observer region, workload and profile dimensions. Input faults,
local cancellation and losing hedges do not count as qualified orchestrator failures.
Selection rejections and pool suspensions remain visible even when no transcode reaches
an orchestrator. Unattributed failures stay unattributed rather than borrowing a DNS IP.

Final segment records retain private session/sequence correlation and replacement setup
time. Operator diagnostics can add existing MistServer output receipts only on an exact
customer tenant, delivery session and sequence match. A receipt establishes output
observed, not seamless viewer delivery. Missing receipts remain unknown. This feature
creates no Livepeer incidents, orchestrator contacts, emails or other notifications.
Capacity errors do not establish an unpatched Nvidia driver.

## Observed work and costs

Versioned gateway accounting separates dispatched attempts, returned reported pixels,
and final gateway-accepted segments. Dispatched source minutes include retries and
hedges. Accepted source minutes count each final logical segment once against its
selected orchestrator and socket; failed downloads and discarded responses do not
contribute accepted minutes. Rendition minutes derive from source duration multiplied
by the accepted rendition count, rather than independently measured output duration.
These facts describe work observed through FrameWorks gateways, not the orchestrator's
other customers, physical GPU utilization, or viewer delivery guarantees.

Service charges use the actual submission session's price multiplied by the pixels
returned for that attempt. They include charged results subsequently discarded or
rejected during download. Expected ticket credit sent is a separate observation at
the gateway's payment-submitted boundary, including non-success HTTP responses; an
ambiguous transport failure does not establish that credit was sent. Neither quantity
proves redeemed earnings. Values retain exact rational numerator/denominator strings
in ETH/wei; no current-price repricing, historical USD conversion or earnings estimate
is performed. Observations are assigned to windows by their completion timestamp.

Raw records retain optional versioned accounting. Missing accounting, unknown charges
and known zero charges stay distinct. The gateway's onchain ticket calculation uses a
256-bit probability fraction, so credit numerators are retained as strings and grouped
with their occurrence counts. Service-charge numerators have a bounded decimal
representation and remain grouped by denominator. The query service adds the retained
fractions using exact rational arithmetic.

`history.work` supplies full-window summaries by identity, observed IP, region and
profile independently of bounded chart samples. Consumers can sum sibling endpoints
for identity totals. Counters that can exceed JavaScript integer precision are decimal
strings. The shared explorer uses integer arithmetic for aggregation and price formatting.
If more than 10,000 work cohort/service-rate groups are required, `work.truncated=true`
returns no work summaries rather than incomplete totals. Exact ticket-credit values
have a separate 10,000-group bound: `work.ticket_credit_truncated=true` preserves all
work and service charges, omits credit amounts and marks affected summaries with
`ticket_credit_incomplete=true`. No partial credit sum is returned. Narrow the time window,
resource or observer region to reduce the query. Older records without accounting are
counted as unaccounted; they are not backfilled from advertised price quotes.

Work snapshots use the same stable-ID deduplication, namespace lease and whole-bucket
replacement as performance snapshots. Five-minute work snapshots retain 180 days and
hourly work snapshots retain 730 days. Long-range work windows cover only whole hours
contained in the requested interval, exposed separately in `work.start` and `work.end`.
Snapshots refresh every five minutes; they are observation analytics, not a billing
settlement ledger. Existing quote history retains its 30-day bound.

## Reliability and retention

Gateways and probers assign stable IDs before enqueueing observations. Spools persist
across restart, default to 64 MiB and 10,000 records, and retain undelivered records for
at most 30 days. Use one process per spool directory on persistent storage. Overflow and
expiry increment loss counters exposed in logs/health reports; this bounds reliability
rather than promising indefinite delivery. Coordinator intake atomically commits the original batch digest, a deduplication
receipt and an owned durable inbox item before returning HTTP 200. It acknowledges
receipt, not synchronous inventory application. Exact retries acknowledge the same
ID; changed bytes under that ID return an explicit conflict. Intake does not take
the inventory scheduling lock. A fair, fenced worker applies bounded groups across
observers, bounded by expanded output, and commits inventory changes, terminal dispositions and the telemetry
outbox together. Per-observer last-processing times rotate service across large
backlogs when output expansion limits a transaction to fewer input records. Invalid clock/signature/catalog facts become terminal rejection
codes instead of retryable 503 responses. Terminal payloads release their byte quota;
IDs, digests, reason codes and timestamps remain for thirty days. Pending intake is
bounded at 100,000 records/128 MiB per platform and 20,000/32 MiB per observer;
capacity returns retryable backpressure without acknowledging the sender copy. Pending items keep
their receipts until processing completes. Outbox removal follows committed Kafka
delivery. Gateway Kafka input is durably received before its consumer acknowledgement
and shares the inventory worker without creating a prober/Kafka feedback loop.

Negotiated uploads carry at most 64 records and 380 KiB of original payload in
one request. The 512-KiB envelope uses base64 so encoding never rewrites receipt
bytes. Each record gets its own committed result; exact replay and ID conflict can
coexist in one response. Receipt rows and byte/record quotas are updated in one
bounded transaction. An older coordinator or Bridge falls back to single-record
uploads. Receiver-wide outages pause uploads rather than hammering later records.

Work polling updates one observer and reads persisted assignments instead of running
the full scheduler. Upgraded probers negotiate POST work polling and include current
queue, clock and loss health outside their observation spool; GET remains available
for earlier binaries. Monotonic durable control sequences reject delayed health
updates. Configured site locations override GeoIP for both scheduling and publication;
region and source-address changes refresh derived facts. Public observer collection
status distinguishes reporting, idle, delayed, unverified and offline sites. A silent
prober is offline and keeps the stale-polling alert firing. Once a prober outside
`NETWORK_OBSERVERS_JSON` has not polled for seven days it is retired: the inventory and
the `network_observer_prober_*` metrics leave it out, so the alert resolves, and as a
silent prober it gets no assignments. Its stored record, measurements and rejection
counts remain, and its next poll makes it current again. A configured prober is never
retired; remove it from `NETWORK_OBSERVERS_JSON` when it leaves service. A gateway that
has not reported for seven days is retired from the inventory the same way, until its next
report. Registered regions are not a promise that every endpoint was tested from every
region.

Probers reserve durable queue capacity before executing measurements. A full queue
pauses collection rather than repeating an already completed check whose result could
not enqueue. Per-record persisted retry schedules let later records progress past
failed ones. Each pending record keeps a small durable retry sidecar, so a failure
does not rewrite the whole queue index. Acknowledgement, expiry and quarantine
remove that sidecar; startup removes orphan retry metadata. Loss counters survive
process restart. Spool corruption or an explicit
ID conflict uses bounded quarantine; generic authentication, transport and server
failures retain the pending record. Current clock discrepancy is checked before new
measurements run. Clock offset is bounded using the control request send/receive
interval: response transit delay is uncertainty, not skew. Confirmed offset beyond
one second stops new measurements; signed assignments and original observation
times are not rewritten. Removing a configured location override allows the next
GeoIP lookup to supply location without resetting delivery evidence.
Earlier daemon loss counters were process-local and cannot establish lifetime totals.

The coordinator `/metrics` endpoint separates intake availability from collection
backlog, rejection and prober control health. Backlog does not remove the intake
endpoint needed to drain it. The CLI renders its vmagent target; dedicated alerts
cover stuck delivery, new loss, retained rejection metadata, clock discrepancy,
stale work polling and failed health reads.

The canonical ClickHouse observation table deduplicates by stable event ID before
analytics. Rollups replace whole bucket snapshots using a distributed namespace lease;
replays never add another count. Rebuilding excludes a bucket whose start predates the
raw retention boundary, so expired partial source data cannot shrink an older snapshot.
The rebuild loop runs every five minutes.

| Data                                         | Retention |
| -------------------------------------------- | --------- |
| Raw observations, quotes, state and coverage | 30 days   |
| Five-minute performance/discovery snapshots  | 180 days  |
| Hourly discovery snapshots                   | 365 days  |
| Hourly workload/decision snapshots           | 730 days  |

Gateway-keyed snapshots follow the same rows: five-minute 180 days, hourly discovery 365
days, hourly attempts 730 days.

Long-range API queries use hourly snapshots. Raw samples and pricing history are limited
to their retained window; missing history is not zero or evidence of downtime. Responses
mark rolled-up and truncated series. Whole-window comparison summaries are queried
separately from bounded chart points. Current inventory retains referenced endpoints;
unreferenced endpoints age out after 30 days without success. The default map hides
endpoints with no success for seven days; `include_inactive=true` includes them.
Inactive catalog metadata with no retained endpoint also expires after 30 days without
a catalog refresh. Identities still in the current contract catalog keep their minimal
inventory metadata.

## Network explorer

FrameWorks and Livepeer share a tabbed `/network` shell, basemap, modifier-scroll zoom
policy and camera state when switching. Livepeer opens on a map with a connected network
overview. Visitors can emphasize availability, returned error outcomes or transcoding
activity; hover reveals endpoint context, and selection opens a worker inspector. When
markers overlap, selection opens a list of the endpoints under the pointer. The worker
directory also exposes endpoints without known coordinates and distinguishes advertised
authorities sharing an IP. Period, region, profile, layers and selected endpoint are
retained in query-string deep links.
Current inventory reachability is explicitly across all measurement regions. The
history-region control scopes returned observations and work; it does not turn a
regional failure into a global endpoint availability verdict.

The overview offers two independent hierarchies: observing regions contain gateway
and prober measurement sites; onchain orchestrator identities contain discovered
worker endpoints. Gateways use cyan square markers, probers amber diamonds and
workers status-coloured circles. Region and identity selection highlights associated
endpoints and opens contextual regional work totals or sibling-worker navigation.
Both explorers draw ringed pins for gateway observations that carry the
`dialedRecently` flag in `orchestratorVantages`. The flag describes the last
report, which can be old. The inspector shows its timestamp and lets visitors
choose among overlapping instances. A located worker replaces only the pin with
the same orchestrator address and resolved IP. Gateway observations alone do
not establish worker reachability or contribute to worker counts.
Unknown locations receive no fabricated coordinates. The public projection removes
individual observer attribution, so site-to-worker traffic paths and simulated regional
connection origins are not drawn. Regional associations remain available in the inspector.
Fifteen-minute and one-hour periods support recent activity; twenty-four hours remains
the default. Prices in worker hover details retain their observed/stale distinction.

The inspector separates overview, observations and FrameWorks work accounting. Worker
overview shows transcoding performance immediately with local output-profile and
measurement-region controls, independent of global filters. It selects an available
profile and region, displays response latency, duration ratio, outcomes and missed
deadlines, and charts that region/profile separately. Discovery charts retain separate
regional series. Window summaries supply metrics independently of bounded chart samples;
when unavailable, the latest chart interval is explicitly labelled. Missing evidence stays unknown, and truncation is reported alongside the
affected details. Quotes use exact rational arithmetic and identify stale observations.
They reflect the observing broadcaster's offered price, not a guaranteed price for every
broadcaster. Raw correlation diagnostics remain restricted to the operator-authenticated view.

### Orchestrator leaderboard

The explorer publishes a sortable leaderboard of onchain identities below the map
(`packages/map-core/network-leaderboard.ts`). Each row aggregates all of an identity's
endpoints over the selected period, history region and output profile:

| Column         | Source                                                                                                               |
| -------------- | -------------------------------------------------------------------------------------------------------------------- |
| Accepted min   | Sum of the identity's `history.work` accepted source minutes; FrameWorks gateways only                               |
| Success        | `successes / qualified_samples` of the identity's `history.resource_summaries` row (attempts, else final segments)   |
| p95 latency    | p95 of the same row: one distribution merged across every IP and region, not a combination of per-endpoint quantiles |
| Price          | Lowest current quote among the identity's endpoints, marked stale like the inspector                                 |
| Service charge | Exact sum of known service charges, shown in ETH; the exact rational is in the cell title                            |
| Ticket credit  | Exact sum of expected ticket credit sent; `Incomplete` when the credit bound was reached                             |
| Stake, cuts    | The resource's chain `economics`; `Unknown` when absent                                                              |

The sort column and direction persist as `lp_rank` and `lp_rank_dir`; rows with an
unknown value sort last in both directions. Selecting a row opens the existing
orchestrator inspector. Catalog identities without an observed endpoint are listed but
open nothing. Truncated work history shows no work ranking rather than partial totals.
The work, success and latency columns describe only traffic through FrameWorks gateways,
not the orchestrator's other customers; charges and credit are not redeemed earnings.

Periscope computes `history.resource_summaries` in one scan per request: every row is
grouped once under its own `profile_key` and once with `all_profiles=true`, from raw
observations or, beyond raw retention, by merging the hourly snapshots' t-digest states.

Latency charts use a zero baseline, labelled millisecond and local-time axes, and
separate regional series. Hover, touch or arrow-key navigation exposes each plotted
sample’s time, value, region/profile and outcome counts. Missing intervals stay gaps.
Discovery history has a time scale, inspectable check counts, and distinct passed,
mixed, failed and unknown states; a bucket with both successful and failed checks
is amber rather than green. Longer metric and accounting definitions sit in disclosures.

The Livepeer map has independent endpoint, gateway-cluster, prober and infrastructure
layers. Reporting gateway positions come directly from observation inventory. The
topology API supplies gateway-cluster positions where a region has no located reporting
gateway and provides the optional FrameWorks infrastructure layer. Gateway telemetry
carries no address of the gateway host, so the coordinator
places each gateway observer from Quartermaster once per catalog interval: at its node's
position (GeoIP of the node's external IP), or else at the centroid of the located nodes
in that node's cluster, the position the cluster layer draws. A gateway whose node and
cluster have no position, such as one on hosts with only private addresses, stays
unknown; region labels never become coordinates. A location in `NETWORK_OBSERVERS_JSON`
takes precedence. Registered probers with known coordinates appear individually;
unknown locations remain in coverage listings. The detail panel lists sibling endpoints
under the same onchain identity and retains regional discovery and performance history.

`website_marketing/test/browser/network-layout.html` is a Vite browser fixture for the
actual marketing routes. It asserts pipeline width, flush timeline actions, shared seams
and map/inspector placement at the embedded viewport. `pnpm --filter frameworks-website
test:browser` (`website_marketing/scripts/browser-fixtures.mjs`) runs it in headless
Chromium at widths 390, 768 and 1280 against the dev server; the CI job
`marketing-browser` and the `verify-marketing-browser` stage of `make verify-prepush` run
that command. The explorer view (`&view=network`) waits for observation data, so it is
not in that run: open the fixture through Vite's `/@fs/` path with `?width=<px>&view=network`
against a stack that serves observations. The fixture is outside the public and build
directories. DOM regressions in
the webapp cover shared rendering, regional queries, exact accounting, marker selection
and the common scroll policy.

V3 gateway state/discovery also refresh the existing non-additive current views, using
observation time as the replacement version. V3 samples do not enter legacy additive
materialized views. Each gateway event is either V2 (legacy `orchestrator_*` tables) or
V3 (`network_observations`), never both, so the GraphQL `orchestratorPerformanceSeries`
sums the two without double counting. Its V3 part counts a gateway's raw discovery and
dispatched attempts exactly as the public projection does: every deduplicated row is a
sample; successes and failures count qualifying rows. Points stay keyed by gateway,
region and IP, so prober observations, whose observer identities are private, are
excluded. The region-keyed observation snapshots mix gateways and probers, so the rollup
loop also writes gateway-keyed snapshots (`network_gateway_rollups`) of each gateway's
discovery and attempts, with the same retention as the observation snapshots. The series
reads raw rows for the last 29 days and those snapshots, whole buckets from the window
start, for older buckets, as `livepeerNetwork`'s long windows do. Legacy outcome rows are
scoped by their gateway cluster owner, not by the stream tenant they also carry.

## Publication boundary

Bridge selects platform tenant scopes from `NETWORK_PUBLIC_TENANT_IDS`; a caller cannot
supply a tenant or request private data through `livepeerNetwork`. Provisioning sets it to the
coordinator's tenant (the system tenant). Gateway observations carry their cluster owner
tenant, so that scope covers the coordinator's own inventory and prober results and the
platform clusters' gateways, never a tenant-owned cluster's. Public history includes
network facts, quotes, coarse errors and regional results. Customer/session identifiers,
manifest hashes, delivery correlation, detailed selection context, raw observer identities
and endpoint assignment internals are removed. Existing platform infrastructure map
visibility remains an independent policy and is not made public by this API.
Measurement site roles, regions, known coordinates and last-seen times are public with
stable opaque IDs so viewers can understand the provenance and coverage of measurements.

The GraphQL orchestrator inventory (`orchestratorsConnection`, `orchestratorInstances` and
the identity and instances of `orchestrator`) always includes the orchestrators the
`NETWORK_PUBLIC_TENANT_IDS` tenants' gateways discovered, for any caller, because it is
the same data `livepeerNetwork` publishes; it does not depend on the caller's access to private
clusters. Rows that name a gateway (`orchestratorVantages`, `orchestratorPerformanceSeries`
and the vantages of `orchestrator`) stay limited to gateway clusters in the public
topology or ones the caller owns or subscribes to.

`livepeerNetwork` is on the anonymous GraphQL allowlist and shares the per-IP rate limit
of anonymous GraphQL. Bridge caches each result for 15 seconds per window and filter set,
with singleflight, and runs at most eight uncached loads at once; a ninth answers
`RATE_LIMITED`. Both ends of every public window, given or defaulted, are rounded down to
a 15-second boundary, so callers sending different times inside one boundary share one
cache entry and one load. Diagnostics serve the window exactly as asked.
`livepeerNetworkDiagnostics` adds endpoint checks and assigned probers, observer delivery
health, and each observation's observer ID and correlation record. It is not on the
allowlist, requires an interactive platform-operator JWT, is audited and is never cached.
A tenant administrator role alone is insufficient. Periscope accepts the projection RPC
only as an internal service call with explicit validated publication scopes. When
historical analytics is unavailable, Bridge still returns live inventory with
`historyStatus: UNAVAILABLE`. Missing configuration and an unreachable or mismatched
inventory are GraphQL errors with `extensions.code` `NETWORK_OBSERVATIONS_NOT_CONFIGURED`
and `NETWORK_OBSERVATIONS_UNAVAILABLE`.

## Candidate hints and rollout

For v0.3.16, apply the observer database expand migration before updating the
coordinator. Deploy Bridge's compatible relay routes before upgrading the manually
installed external probers. Their existing private environment and persistent
StateDirectory remain in place. Older probers keep the single-record protocol;
updated probers negotiate bulk and control-health support. Retained invalid clock
records become terminal dispositions at the receiver, allowing later valid data
to drain without editing timestamps or clearing the spool. Collection recovery
requires current health and falling queues, not just a successful work poll.

The coordinator feed is optional. Gateways default to shadow mode and continue their
local contract discovery, pool health, suspension, ticket, pricing and compatibility
checks. Supplement mode adds fresh URLs only for identities already eligible in the
local onchain set. Missing, stale, malformed or empty feeds preserve local candidates;
the coordinator cannot strand a gateway by returning an empty set.

The gateway fork's local `replace` of `monorepo/pkg` points to the adjacent feature
checkout for review. Pin a published compatible package revision before building that
fork independently. No upstream changes, deployment or remote testing are implied by
this workspace implementation.
