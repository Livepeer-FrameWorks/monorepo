# Multiregion Topology

FrameWorks runs one control plane and one set of durable data stores in an aggregator region, and a full media and realtime cell in every region. A viewer, publisher, or API client in a region is served by that region's cell; events and control mutations that need the durable stores travel to the aggregator. Production has two regions: `eu-west` (aggregator) and `us-east`.

## What runs where

| Component                                                                        | Placement           | Reason                                                                                                                                                                                                                                                                                          |
| -------------------------------------------------------------------------------- | ------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Quartermaster, Commodore, Purser, Navigator, Periscope-Query, Periscope-Metering | Aggregator region   | They own or read the central databases and the aggregator Kafka. The CLI rejects placing Commodore, Purser, Periscope-Query, Periscope-Metering, or Periscope-Ingest outside the aggregator region.                                                                                             |
| Periscope-Ingest                                                                 | Aggregator region   | It projects every region's analytics and raw triggers into the central ClickHouse.                                                                                                                                                                                                              |
| Kafka                                                                            | Every region        | Producers write locally; MirrorMaker2 replicates between regions. See [multiregion-kafka-mirrormaker.md](multiregion-kafka-mirrormaker.md).                                                                                                                                                     |
| Decklog                                                                          | Every region        | Media-plane producers use their own region's pool; central writers use the aggregator region's pool through `decklog.<aggregator region>.internal`.                                                                                                                                             |
| Signalman                                                                        | Every region        | It serves local subscribers from local events plus mirrored copies of every other region's realtime events.                                                                                                                                                                                     |
| Foghorn                                                                          | One cell per region | Each cell has its own Redis (Sentinel in production) and its own Foghorn database. Every configured Redis topology (URL, single, Sentinel or Cluster) must connect during bounded startup or Foghorn exits. Redis loss also fails live health; a recovered client retains its placement wiring. |
| Edges                                                                            | Any cluster         | An edge is controlled by one Foghorn cell at a time.                                                                                                                                                                                                                                            |

## Control-plane replicas

Quartermaster, Commodore, Purser and Periscope-Query run as replicas on several aggregator hosts (manifest `hosts:`). Every replica serves every RPC; there is no primary.

- Callers dial `<service>.internal`, which Privateer answers with every running instance. Dependencies on these four services have global DNS scope (`pkg/topology`), so a caller resolves the replicas on hosts of every cluster, not only those that share its own cluster. The shared clients (`pkg/clients/{quartermaster,commodore,purser,periscope}`) dial through `grpcutil.ReplicaTarget`: gRPC `round_robin` over all resolved addresses, with client health checking against the standard health service. A replica that shuts down reports `NOT_SERVING` before its listener closes (`pkg/server.DrainGRPCHealth`) and leaves the pick set first. Keepalive pings (30 s, 10 s timeout) tear down a connection to a host that died without closing its sockets; every gRPC server is built with `grpcutil.NewServer`, whose enforcement policy (15 s minimum) admits them.
- A replica can also vanish silently: a null route or partition sends no FIN or RST and its process keeps running. Every FrameWorks gRPC client dials with a shared keepalive (`grpcutil.ReplicaClientKeepalive`, or `ControlStreamKeepalive` for Helmsman's control stream and Bridge's Signalman pool; `pkg/grpcutil/keepalive_test.go` refuses a dial without one), which also sets `TCP_USER_TIMEOUT` to its 10 s timeout: an RPC the silent replica never acknowledges drops its connection within 10 s and later RPCs go to the survivors, and an open stream to it fails within 40 s. Postgres ends the silent replica's sessions, and the session advisory locks they hold, within about 30 s (`docs/architecture/database-ha.md`), ClickHouse connections probe idle sockets the same way and spend at most 5 s connecting to a silent address before the next one, Redis leader leases expire after 15 s, and Kafka removes a silent group member after its 45 s session timeout. Stack scenario 115 black-holes one replica of every replicated service at once and holds the survivors to these bounds. Postgres and ClickHouse client sockets set `TCP_USER_TIMEOUT` to 30 s on Linux, so a statement sent to a silent database server fails within 30 s. Bridge's MCP calls to a Skipper spoke are bounded to 5 minutes (Skipper's own write timeout) over connections probed every 5 s once idle for 10 s.
- Privateer starts before `.internal` resolves, so the CLI gives it every Quartermaster mesh address as a comma-separated `QUARTERMASTER_GRPC_ADDR`, and its client fails over between them.
- Operator commands reach one replica: a mesh-mode context dials the same address list, an SSH-tunnelled one opens its tunnel to the first host that accepts it.
- Background work tolerates every replica running it. Outbox and obligation workers claim rows with `FOR UPDATE SKIP LOCKED` leases, invoices are unique per tenant and period, and Kafka consumers share one group. Work that must run once at a time takes a session advisory lock (`pkg/database.SessionLeader`, `WithSessionLock`): Quartermaster's health poller and gRPC health watches run only on the elected replica, Commodore's hourly media-authority reconciliation, retention and activation-backlog sweeps run only on the replica holding their lock, and Purser's startup Stripe tier sync runs one replica at a time. Purser re-reads a Livepeer gateway's deposit under the funding signer lock before it tops it up. `pkg/outbox` workers renew the leases of a claimed batch every third of the lease while it runs and stop dispatching a claim whose lease is lost or could not be renewed in time, so the Lookout, Bosun, Purser invoice email and provider webhook inbox leases are one minute: rows claimed by a silent replica return to the queue within a minute. Each claim stores its lease end; a row a replica that does not renew claimed carries none after its `claimed_at` and is left for that replica's longer lease, so a rolling upgrade from such a release does not send a row twice. Foghorn's stream cleanup, staging cleanup and thumbnail recovery jobs renew their one-minute claims the same way (`outbox.LeaseKeeper`), so a batch is sized by the work it holds back from peers, not by what fits in one lease.
- A replica that is cut off from its peers and monitoring but still reaches its stores (a half partition) keeps its leases and keeps doing elected work correctly; FrameWorks does not step it down, because leadership is decided only by the store the lease lives in, as in Kubernetes leader election and Patroni, and survivors have the same store access. Instead each elected job's holder records its identity, a heartbeat and its last finished work in the service's database (`periscope.elected_jobs`, `quartermaster.elected_jobs`, `commodore.elected_jobs` for the media-authority sweeps) or, for Foghorn's PeerManager, in the cell's Redis (`pkg/electedjob`). Periscope's replicas take each ledger's chunk lock in turn, and only a pass that rebuilds a chunk updates the ledger's record, so it names the replica that advances the ledger and not one that found it caught up seconds later. Every replica exports what the store says as `frameworks_elected_job_*` metrics, so monitoring sees the leader and its progress from any reachable replica. `ElectedJobNoProgress` fires when no holder finished work within the job's deadline, `ElectedJobLeaderUnobservable` when the stored holder heartbeats but no scraped replica identifies as it, and `ElectedJobStoreUnobserved` when no replica can read the records. Stack scenario 116 half-partitions the Periscope ledger leader and holds the survivors to this, and scenario 120 half-partitions the Quartermaster health poller's holder and requires every other instance to stay healthy and in DNS while a peer takes the election.
- Quartermaster's health poller is the one elected job whose output depends on where it runs: its verdicts decide which instances Navigator publishes in DNS, and a half-partitioned holder would see every other host fail and take healthy servers, possibly a whole region, out of DNS. Each round therefore probes every due instance first and judges the round as a whole before it writes (`api_tenants/internal/handlers/poller.go`, `holdUnhealthyVerdicts`). When the round got a healthy answer from at most one host and instances on two or more other hosts would turn from healthy to unhealthy, the round is what a cut-off observer sees, and those instances keep their healthy status; the write still refreshes their last check for the DNS freshness gate. Recoveries, failures on the one host that answered, and instances not stored as healthy are recorded as usual. A failure confined to one other host is always recorded, so a dead server is marked even in a two-server deployment. A poller that reaches two or more hosts has a path off its own host, so instances on several other hosts failing together, such as a whole region going down while another region answers, are marked unhealthy. This follows the Kubernetes node controller, which stops evicting when every zone looks down at once and assumes the controller is cut off but still evicts from one fully failed zone while others are healthy, Envoy's outlier detection, which always ejects at least one host and stops trusting health when too few hosts remain healthy, and Patroni's failsafe mode, which keys a leader's behaviour to whether it can reach its peers.
- A suppressed round increments `quartermaster_health_poller_suppressed_rounds_total` and `quartermaster_health_poller_held_verdicts_total`, records no progress for `quartermaster-health-poller`, and the replica gives the election up and does not ask for it again for one jittered poll interval (`interval × 1.25`), so a replica with a working network takes the poller over within a round and records real verdicts, including the cut-off host's own instances as unhealthy. With no peer, or when every replica sees the same failures, the replica takes the election back and the verdicts stay held. `QuartermasterHealthPollerSuppressedRound` fires on the counter from any replica monitoring can scrape; a cut-off holder cannot be scraped, so for it the stalled progress record raises `ElectedJobNoProgress` and `ElectedJobLeaderUnobservable` from the survivors, and its counter reaches monitoring once the partition heals. If instances on several hosts really are down while the poller reaches at most one host, they stay in DNS until a poller that reaches two or more hosts marks them; DNS then keeps serving the last healthy set rather than none, and `ElectedJobNoProgress` fires once suppression outlasts the poller's progress deadline.

## Realtime delivery

Gateway routes GraphQL subscriptions to its own region's Signalman replicas. It opens one upstream Signalman stream per `(tenant, channel)`, shares it across every local subscriber of that key, gives each subscriber a bounded queue, and closes a subscriber that falls behind instead of blocking the others. Upstream streams run over a small pool of HTTP/2 connections per Signalman address.

Delivery to subscribers is at-least-once. Signalman suppresses most duplicates from the bare and mirrored topic copies with a bounded event-ID window, which does not survive a restart.

Pooled Bridge-to-Signalman connections use the shared control-stream keepalive:
an idle active stream sends an HTTP/2 ping after 20 seconds and closes the
transport if no acknowledgement arrives within 10 seconds. A silently broken
connection therefore ends the subscription, allowing its existing reconnect
loop to open a replacement and recover missed session revocations from
Commodore. The shared server policy accepts these pings; unused pooled
connections send none.

Signalman's broadcast consumers intentionally start at Kafka's latest offset
when their consumer group has no committed offset. Lag accounting uses the end
offset as that missing-commit baseline, so a new latest-reset consumer reports
zero lag rather than the topic's lifetime depth. Durable earliest-reset
consumers continue to use zero. Metrics for partitions no longer returned by
Kafka are deleted so removed topics and partitions cannot leave permanently
firing stale series.

## Durable events and billing

Quartermaster and Purser write service events into their own outboxes inside the transaction that changes state, and drain workers deliver them to Decklog; see [service-events.md](service-events.md). A cluster with no owner produces platform-scoped `cluster_created` and `cluster_updated` events without a tenant.

Raw Mist triggers from every region reach the aggregator through MirrorMaker2, where Periscope-Ingest projects final facts and metering. Usage in a region is billed once its trigger copy reaches the aggregator; Kafka retention bounds how long a regional outage can last before unreplicated triggers are lost.

## Private cluster ownership

A tenant-private cluster is controlled by one platform Foghorn cell, recorded as `control_cell_id`. Every running Foghorn of that cell serves the cluster, so losing one replica leaves its siblings serving it, and provisioning runs never remove those assignments. An operator moves a cluster to another cell with `frameworks admin clusters reassign-control-cell`; the previous cell releases the cluster's edges, they reconnect to the new cell, and the move completes once no live edge is observed by another cell. See [foghorn-ha.md](foghorn-ha.md) for the control-cell model and reassignment flow.

Operator node inspection resolves a private cluster's current controller through
Quartermaster before choosing its manifest Foghorn pool. A private cluster needs
no matching static Foghorn service entry. The original private node identity is
preserved in the health request, and a later invocation re-resolves assignment
after a cell move.

Mist balancer URLs address the serving control cell's public Foghorn pool.
The signed capability retains the edge's private cluster and node identities;
controller routing does not broaden its source-lookup authority. The public
source route accepts Mist's optional final slash and rejects extra operations.

Federated lifecycle refreshes use the tenant retained with the stream's tracked
generation and revision. Incomplete volatile stream state cannot erase that
ownership; conflicting state withholds the refresh. Initial broadcasts reject
missing or conflicting tenant identity, and receiving cells retain their tenant
and peer-channel identity checks.

## Media placement

Which clusters may ingest or serve a stream is decided by media placement policy: tenant and stream rules compiled by Commodore into signed media authority and enforced by Foghorn at routing and final admission. See [media-authority.md](media-authority.md).

## Tenant alias geographic routing

Root media entrypoints and branded tenant aliases use the same Bunny record
builder and geographic-routing policy. Quartermaster node coordinates survive
the alias address adapter and worker, so both paths send validated latitude and
longitude to the provider. Missing or invalid coordinates use the shared
non-geographic fallback; they are not replaced with a tenant's primary region.

An alias pool contains the tenant's authorized, healthy service members, with
applied-certificate ACKs required for edge members. GeoDNS selects among the
eligible locations. The tenant's primary/official cluster metadata does not pin
an otherwise global alias to that region or remove its other authorized cells.
A branded alias and a node-specific Resolve recommendation are separate endpoint
forms. Resolving does not replace the stable alias after an error.

## Media DNS and gateway health

Quartermaster accepts only the canonical `edge-cap-{node}-{service_type}` row
when it compares and updates Foghorn-reported edge capability health. Historical
aggregate/instance rows do not participate in transition detection, so a full
snapshot cannot alternate between two rows for the same node and wake Navigator
on every interval.

Global Bunny entrypoints aggregate healthy nodes from active
`platform_official` clusters with one cluster-scoped inventory read per cluster.
Private-cluster candidates cannot authorize clearing a platform root record.

The Livepeer gateway binds its API to loopback and is exposed by the node's
`media_ingest` reverse proxy. Each running gateway keeps a stable physical name
at `livepeer-gateway.{node}.infra.{root}`; the proxy exposes only GET/HEAD
`/healthz` in addition to publish routes. Quartermaster probes that HTTPS URL.
Physical identity DNS is gated by desired ingress and active-node state, not by
the result of the probe that depends on that DNS record. Pooled `livepeer.*`
discovery remains gated on a fresh healthy result.

Livepeer gateway discovery uses the cell that owns the admitted ingest session
or assigned processing job. Media placement chooses that owner; gateway lookup
does not make another placement decision from tenant origin, official or
preferred-cluster metadata. Every selected gateway must send authorization to
a Foghorn serving the owning cell's durable job state. Healthy gateway replicas
in that cell form the broadcaster failover set. An instance in another cell is
ineligible even when healthy: that cell's local database cannot validate this
job's session. A gateway's cell is the control cell of the media clusters it is
assigned to serve, whose Foghorn its auth webhook targets, not the cluster of the
host it runs on: a gateway on a regional or services host still serves its media
cell. Quartermaster reports no cell for a gateway whose assignments span cells,
so no Foghorn selects it. Missing eligible gateways retain the existing local AV fallback.
Provisioning gives each gateway every replica of that cell's Foghorn as auth
webhooks, each by its host mesh name, in order: first the replica on the
gateway's own host when there is one, otherwise one chosen by a hash of its host
name, so gateways on different hosts spread across the replicas; then the
others (`auth_webhook_fallback_urls`). go-livepeer asks the next replica only
when one gives no answer (unreachable, timed out, `5xx`); a refusal is final. A
silent Foghorn replica therefore does not stop any gateway of its cell from
authorizing new streams while another replica answers, and a replica that gave
no answer is asked last for 30 s, so only the first stream after it went silent
waits out its 2 s dial. A shared name does not give this failover: go-livepeer
would spend that dial budget on the first A record, and Privateer service names
span every cell.
Playback may still federate independently to another cell.

Accepted generations retain their processing snapshot. Deploying a corrected
discovery implementation does not rewrite an already-running job's gateway
assignment; the next admitted generation or processing dispatch uses the new
discovery result. Cross-cell transcode-job movement requires an explicit
ownership/authorization protocol rather than a gateway-list fallback.

## Not built

- Per-cluster protocol allowlists do not exist; a cluster accepts every ingest protocol its edges support.
- A region with a single edge node has no media redundancy until more edges join its cluster.
- Periscope-Ingest has no regional ClickHouse; aggregate ingest runs only in the aggregator region.
- Storage-less private origins cannot yet write durable artifacts through another cell's storage.

## Growth triggers

- **A third region.** MirrorMaker2 links form a full mesh, so replication and Signalman consumption grow with the number of regions. Before adding one, move realtime replication to subscriber-aware forwarding or partition-aligned stream ownership; see [multiregion-kafka-mirrormaker.md](multiregion-kafka-mirrormaker.md).
- **Regional analytics.** Moving Periscope-Ingest out of the aggregator requires regional ClickHouse first.

## Publisher admission across a remote database

The [publisher admission protocol](publisher-admission.md) bounds normal cell SQL
to one authority/session preflight, one atomic preparation and one atomic
confirmation, with source CAS between the two transitions. A ready signed pair
avoids central configuration rebuilding; global ownership remains a separate
lease. This supports the existing topology without provisioning a new database.
Every remaining operation still pays the physical database RTT. Autonomous
regional durability requires a regional quorum and its own backup/failover
policy; a remote read replica or an extra regional member of an EU-majority
quorum does not make publisher writes local.

## Background tenant control recipients

Quartermaster's tenant-scoped `GetTenantControlRecipients` classifies media
clusters and maps them to canonical Foghorn control cells without evaluating
billing admission, capacity eligibility or health. Proven central-only access
entries are excluded; tenant-private clusters use their assigned controller.
Revoked access and unhealthy media cells can still require delivery.

Commodore combines this inventory with its durable active/last ingest and media
object/tenant authority targets. Historical execution cells remain recipients
after access removal or controller movement. Independent discovery failures
retain known delivery progress and incomplete coverage remains retryable. A
missing canonical identity cannot become an authoritative empty inventory.
Delivery concurrency is bounded and reserves caller time for later recipients.

Purser's existing revision-fenced refresh row completes after required cache
invalidation and authority-refresh acceptance both succeed. A failed invalidation
still allows authority refresh to proceed, but keeps the row pending. Retries use
the same source event ID, preserving Commodore's deduplication and authority
validity. A recent-failure alert aging out is distinct from durable convergence.
