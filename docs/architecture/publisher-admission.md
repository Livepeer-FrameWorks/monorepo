# Publisher admission

Ordinary push ingest uses a signed configuration snapshot, a separate global
ownership lease, and two atomic cell database transitions. This keeps database
branching beside the data when a Foghorn's database is across a WAN. It does not
require regional database provisioning. Regional durability remains a separate
[topology choice](multiregion.md).

## Ready admission

The production coordinator is `triggers.Processor.ProcessPublisher`. Both unary
and legacy control transports call it. Atomic transitions activate only for a
ready schema-4 pair with complete publisher configuration and an edge that
supports durable settlement. Unary callers carry that contract; legacy messages
advertise it with the valid publisher deadline added alongside settlement WAL.
Older or malformed legacy messages retain synchronous denial cleanup, including
when the cell already holds schema-4 authority. Before that barrier,
cold discovery and mixed cells retain the compatible Go mint/projection path
and its synchronous cleanup. A cell cannot create a new atomic generation
while an older live replica could own its renewal. The ready schema-4 path makes three Foghorn SQL
calls and one Commodore lease RPC, with a Valkey source CAS between preparation
and confirmation:

| Step                             | Responsibility                                                                                                                                                                                                                                                          |
| -------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `GetPublisherAuthorityPreflight` | Read the coherent tenant/object pair by credential digest and find this node/execution's existing session cluster in one call. Seed the existing placement-pair cache with the verified pair.                                                                           |
| `AcquirePublisherLease`          | Check Commodore's current published versions, payload digests, cell audience, lifecycle, billing, owner activity and destination grant; acquire or refresh the exact execution's 30-second lease.                                                                       |
| `PreparePublisherAdmission`      | Under execution → tenant → stream locks, check abandonment, idempotency, takeover, close tombstones and tenant capacity; insert or resume a pending generation and allocate its source revision. Persist connected/idle and DVR-stop obligations in the same operation. |
| Source CAS                       | Project only that generation and revision through the existing Valkey fence.                                                                                                                                                                                            |
| `ConfirmPublisherAdmission`      | Recheck the unended generation, execution marker, source revision and decision expiry; mark active and atomically persist protected output and admission-effect obligations.                                                                                            |

The SQL routines are versioned, VOLATILE, invoker-security functions with a fixed
search path. They contain no external I/O or commits. Each generated call is one
implicit transaction; the application consumes its result before treating the
operation as committed. Go generates event/generation identities once and
reuses them on database retries. Tenant capacity reads happen after the tenant
lock, including when the caller waited behind another publisher.

A signed permission is reusable configuration, not exclusive ownership. The
ready path does not call `ValidateStreamKey`, Purser, or Quartermaster to rebuild
configuration. Commodore checks its own current publication; it does not accept
caller-supplied configuration as permission. A stale cell copy takes no lease
and can return the current cell-specific signed tenant/object pair. Foghorn
checks both identities, applies the envelopes through its normal trust,
audience, expiry and restore fences, and revalidates the presented credential,
current configuration, limits and hard placement constraints. Only a newer
verified pair permits one more exact-pair lease call, with the same execution
identity and original deadline. The installed pair remains useful to the next
attempt even if authority changes again. Missing deliveries or an older server
without the pair still require bounded shared filling and refusal. Normal
matching admission retains one lease call.

Saved recording settings and signed publication are separate freshness states.
Chapter mode/interval and recording-enabled writes enqueue stream authority work
in their owning transaction, including edits made while creation is compiling.
Before publishing complete publisher configuration, Commodore locks the stream
and checks those captured settings against the saved row. A superseded compile
cannot advance the current publication; its durable obligation remains retryable.
Publisher acquisition takes the same stream lock before the authority pointers.
For a new execution, a published recording configuration behind the saved row
returns `FailedPrecondition` with `recording.frameworks.network` /
`RECORDING_POLICY_PENDING`, without acquiring a lease or returning the same stale
pair as a remedy. This is a reachable owner, so it cannot enable outage admission.
Once publication catches up, a lagging cell uses the signed-pair exchange above.
An exact, fresh execution already accepted under its pinned configuration may
resume; a chapter-only edit does not block non-recording ingest. These checks add
no cross-service policy RPC to the ready path. Cold execution-fenced claims also
recheck the configuration they discovered before acquiring their lease.

Denials remain denials. Capable edges' cold validating claims also carry node/cell/execution
identity, serialize against the same global abandonment fence, and require an
explicit server acknowledgement of fencing support. Outage admission retains the signed deterministic owner
and the existing partition limitations in [media authority](media-authority.md).

Identity, process/DVR settings, opened output configuration, limits and placement
versions come from the same pair. Destination-specific grants and attribution
use the publishing node's actual cluster, which can differ from the historical
origin/outage owner. Placement must decide on those exact versions before
preparation, and preparation and confirmation check the decision's expiry.
Invalidation epochs prevent an older preflight read from repopulating a pair
cache after a newer local apply. Missing publisher configuration cannot hide a
signed tenant/object denial.

Exceptional takeover, stale-owner recovery and divergent source repair may
perform more operations. They retain exact-generation fences and are not the
normal latency bound. Unknown, live or other-cluster lease owners remain
exclusive; a duplicate is released only with durable proof that its owner ended.
Helmsman can bring that proof about for a publisher on its own node that delivers
nothing; see [Silent publishers](#silent-publishers).

DVR stop obligations commit with preparation/settlement. Bounded, nonblocking
hints wake the existing DVR recovery worker immediately after commit; network
sends occur on that worker. Lost hints or a crashed process retain the durable
periodic recovery path.

## Publisher ownership across cells

Commodore allocates `publisher_lease_epoch` on the stream row whenever the
cluster, cell, node or execution owning its lease changes. The counter survives
release. Replaying the same execution or refreshing its signed configuration
retains the epoch. Renewal and release of a fenced session compare its epoch as
well as its exact execution tuple; a refused release cannot abandon the current
execution. Existing clients without an epoch retain their execution-token
contract during rollout.

Foghorn persists that epoch on the admitted generation and transports it with
source advertisements, accepted pulls and placement receipts. Epochs order
owners across cells. `source_revision` orders transitions within one cell and
owner; counters allocated by different cell databases cannot order a handoff.
Conflicting identities in one epoch are refused. A withdrawal retains the owner
fence so a delayed live advertisement cannot restore it. A legacy peer hint is
not allowed to veto admission already serialized by a current global lease.

Before accepting a new source pull or its physical DTSC connection, the source
cell verifies its active session and reads the exact current Commodore lease.
An expired, replaced or unverifiable lease refuses the new connection. This
check is per source admission, never per media frame. Advertisements and signed
configuration grant no right to extend an ownership lease.

Lease expiry alone cannot fence an isolated media process. Existing media
connections may drain their old generation; source identity and media-process
isolation must prevent that generation from overwriting or cleaning up its
successor. The lease/leader distinction is also explicit in
[client-go's leader election contract](https://github.com/kubernetes/client-go/blob/master/tools/leaderelection/leaderelection.go).

Protocol 11 separates logical stream identity from physical Mist buffers. Each
publisher uses `live+<internal>_fw1p_<generation UUID without hyphens>`; each
accepted relay uses `live+<internal>_fw1r_<pull attempt UUID without hyphens>`.
The persisted session and receipt authorize those exact names. Names alone
confer no authority. Existing sessions retain their recorded layout. Unknown
or older destinations cannot consume an isolated source. Registry and authority
lookups normalize physical names to their logical key; source admission reads
current shared ownership even when a replica has an older cached entry.

Completed source receipts carry the lease epoch, source runtime and destination
runtime through creation, consumption and acceptance renewal. Playback grants
combine signed policy with the serving node's current runtime, so a policy
refresh cannot redirect a viewer to a generic or superseded buffer. Delayed
observations and cleanup affect only their recorded generation. Policy changes
and revocations cover all retained live generations, while a physical drain
command continues to target exactly one runtime.

Confirmed account stops include the publisher runtime identified by the captured
generation even when Mist lists no viewers. The edge checks that generation and
verifies the same exact runtime's input, output and viewer counts before
acknowledging termination; a different publisher generation stays outside scope.

Retired-publisher drain effects use the ordinary twelve-attempt or acknowledgement-wait limit.
Unconfirmed failed drains remain terminal and are removed after thirty days. An authenticated,
tenant-scoped late acknowledgement can complete a retained failed effect and requeue its remaining
cleanup; time alone never revives it. Drain commands and replies carry the tenant alongside the
node and generation fence. A natural publisher end does not emit `stream.ingest_disconnected`;
that event requires completion of the requested platform stop.

### Rollout and rollback

Apply the Commodore and Foghorn expand migrations before their new binaries.
An upgraded edge declares control protocol11; older edges retain their existing
layout0 sessions and cannot accept an isolated relay. Complete the edge upgrade
before claiming the physical handoff fix for that edge. Existing generation
bindings are never rewritten by a reconnect or heartbeat.

The release catalog disables automatic rollback of Commodore, Foghorn and
Helmsman across this runtime contract. Previous binaries cannot interpret the
new physical identities or a persisted version2 recording handoff. Recover a
failed rollout by repairing the new version; do not automatically restore an
older binary over an active isolated execution.

### Recording continuation

A short reconnect on the same source node retains its recording through an
explicit source handoff. Each connector still gets a distinct ingest session and
physical generation; continuing a recording does not reuse its predecessor's
admission or public session ID. Under the artifact lock, Foghorn persists the new
ingest generation and a `source_handoff_pending` descriptor containing both
runtime names before dispatching. Progress and terminal reports are checked
against that writer binding under the same row lock. Old reports cannot
acknowledge or finalize the replacement. Only confirmed replacement progress
clears the handoff obligation; the recording.started event is not repeated.

Helmsman fsyncs the local transition before stopping the old writer. It starts
the replacement only after the exact writer has exited the same Mist
controller incarnation, or an exact writer-end proof establishes completion.
Writer-end proofs are persisted independently of the manager lock. Append
retains the parent manifest and uses generation-specific segment filenames:
Mist reconstructs its counter from retained playlist entries, which cannot
protect filenames pruned from a rolling playlist. A lost start reply is
reconciled by exact writer identity and never blindly reissued.

If a sidecar restart or an ambiguous native call leaves replacement issuance
unknown and no writer can be confirmed, continuation is cancelled durably. The partial recording is
settled with a retained stop obligation, and the still-live publisher is handed
to recording-intent recovery to start a fresh recording. A late old writer
cannot alter that fresh recording's files. This interrupted case can create a
recording boundary; it must not silently stop capture or reopen the old writer.
Clean native rejections remain retryable; unknown results do not become clean
rejections. Stops serialize with the local handoff and cancel it before draining.

## Request lifetime and shared work

Helmsman starts the request lifetime before its causal queue. The shared
`mist.PublisherResponseTimeout` is four seconds, the edge's useful response
window. Foghorn receives the remaining unary deadline and cancellation; it does
not start an independent three-second background operation. Legacy stream
messages carry the publisher deadline and enter the same coordinator. Admission
has at most 64 active and 128 waiting requests per replica; waiting consumes the
caller's lifetime. This resource bound is separate from publisher capacity.

After node-key registration, Foghorn issues a random, connection-bound unary
capability over the authenticated control stream. `AdmitPublisher` requires
that capability and a deadline, overwrites caller node/cluster/cell attribution,
and cancels on control-stream replacement or loss. The unary call uses the same
pinned endpoint/channel as `Connect`; it is not independently round-robin routed
to a replica that does not own the node. A failed unary request is not replayed
through the legacy transport with an ambiguous outcome.

A configuration fill belongs to the cell, rather than one publisher. Concurrent
misses join one fill. Each caller waits at most two seconds within its own
remaining lifetime; the shared compile/fetch/apply may continue for up to 30
seconds with at most 64 concurrent fills. The bound covers Commodore's existing
compile lifetime and WAN apply work. A timed-out first waiter therefore does
not discard a bundle needed by the next attempt. A complete, ready, unexpired
pair is still required before granting access. Existing refresh/backoff and
negative-cache rules apply.

Deadlines bound useful work and resource retention. Authority expiry, request
lifetime, lease expiry, retry attempt limits and recovery retention have separate
correctness roles. See [gRPC deadlines](https://grpc.io/docs/guides/deadlines/)
and [cancellation](https://grpc.io/docs/guides/cancellation/). Lost acknowledgements
can hide committed side effects; [AWS's retry guidance](https://aws.amazon.com/builders-library/timeouts-retries-and-backoff-with-jitter/)
explains why retrying needs an idempotency identity rather than an assumed rollback.

Only an actual local or gRPC deadline expiry is reported as an ingest timeout.
Authority churn or an unavailable dependency has its own explanation, rather
than implying that the caller exhausted its deadline. A proven hard placement
denial is checked before taking a lease; final current-policy, capacity and
ownership validation still decides admission.

## Silent publishers

A publisher whose network vanishes without closing its connection leaves its
connector in Mist until Mist's idle limit. Foghorn cannot see that nothing
arrives anymore and refuses the same stream key as `DUPLICATE_INGEST`. Helmsman
therefore does not pass that refusal on at once when the key's current publisher
is a connector it admitted on this node (`control.AdmitPublisherContext`):

1. It reads the publisher's progress every second: the bytes and packets of that
   connector's own Mist session and the media position of the stream.
2. If the media position advances twice, or a value cannot be read, the refusal
   stands. A delivering publisher is never interrupted by a second one. The
   session counters are five seconds old, so those of a publisher that vanished
   just now still move; they prolong the watch, for ten seconds at most. The
   refusal stands when they have not stopped by then.
3. Once nothing has moved for three seconds, Helmsman ends that one session with Mist's `stop_sessid`.
   The connector closes and fires `PUSH_INPUT_CLOSE`; the stream, its buffer, its
   viewers and its recording go on as after any quick reconnect. No process is
   signalled by PID.
4. Once the close is in the WAL, Helmsman asks Foghorn once more under the same
   trigger UUID. The causal order delivers the close first. A second refusal is
   final.

The session is proven to be the admitted publisher's by the runtime name, which
is bound to one publisher generation, or, in a runtime that publishers share, by
the admitted PID among Mist's `sourcepids`. There must be exactly one publisher
session on the runtime. Mist reports session counters as of five seconds ago and
does not list a younger session, so a publisher admitted within the last five
seconds stays. The admission is read from the persisted generation record and
survives a Helmsman restart.

The hold can outlast one Mist attempt. Any HTTP answer would end Mist's delivery,
so an undecided attempt is left unanswered, and Mist's next attempt with the same
UUID joins the hold. Each execution is held once. Publishers refused because of
the same incumbent share one hold; Foghorn then admits one of them. When no
request waits anymore, the incumbent is left alone.

A connected publisher that sends nothing at all, neither media nor protocol
traffic, is silent too: when its owner starts a second publisher with the same
key, the new one wins. An RTMP encoder that is paused but answers Mist's pings
moves the received bytes and stays.

A publisher on another node is outside this: its node decides about its own
connectors, and the refusal stands while that node is connected.

Foghorn does not keep a `DUPLICATE_INGEST` refusal in its blocking-trigger replay
cache, so the second question is decided anew on the legacy transport too. An
older Foghorn replays its refusal there: the publisher is refused, and its next
connection is admitted because the silent one has ended.

## Unknown results and settlement

The idempotency identity is node plus Mist execution UUID; a generation and its
source revision are durable. A lost prepare/confirm reply is an unknown result.
A retry reads that execution and resumes its generation rather than allocating
another. Even an active resume confirms its current fence before returning
accept, because abandonment may have won after preflight. Durable effects are
not replayed by an active resume.

Helmsman's existing trigger WAL owns the final response outcome. It persists
an accepted generation before returning acceptance to Mist. A definitive
refusal, or an execution whose entire Mist delivery lifetime ends without an
accepted response, creates a durable abandonment obligation. Foghorn verifies any existing execution's connector PID before recording
the node/execution marker and acknowledging it, so a malformed duplicate cannot
retire an accepted execution. Every definitive forwarded domain denial reports
abandonment, unless that same execution's accept already reached Mist. Late preparation and
confirmation cannot admit it. A request timeout alone does not synchronously
retire a possibly committed generation.

Foghorn's recovery job settles abandoned generations and pending generations
past `mist.BlockingTriggerLifetime`. Atomic settlement checks the current row
under the same execution/stream fences, advances the offline revision and
persists idle/DVR-stop obligations. A lapsed scan cannot retire a generation
that became active before settlement acquired its lock.

Legacy generations use their legacy retirement transition. Their abandonment
marker remains pending until the exact metadata-free tenant/stream/cluster/token
lease is released, including retries after the session has already ended.
Recovery keeps local session completion (`publisher_sessions_settled_at`) separate
from global lease forwarding. A bounded marker queue is selected before looking
up its sessions; executions that never minted also finish this local phase. A
marker completes locally only when no open session remains, while the marker
itself continues to prevent a late mint. Central outages cannot keep completed
local work in the scan. Expired pending sessions use their own partial index.
Retention requires both phases to finish, within the existing two-day hard cap.

Credential lookup includes inactive/tombstone authorities, so its digest index
covers those lifecycles. Legacy cleanup and connector-identity checks share an execution index that covers
ended rows and both protocol versions. The next release includes online index creation and readiness checks;
startup capability verification also requires both settlement-phase columns.

The job also forwards every new abandonment marker to Commodore, including
executions with no local session. `AbandonPublisherLease` and acquisition share
a cell/node/execution lock: abandonment releases only that exact lease and
prevents a later acquire of that execution. This covers a committed lease whose
reply was lost before cell preparation. Lost abandonment acknowledgements leave
the forwarding obligation pending for retry. Ended generations release leases
in an owner-fenced batch; acknowledgement is persisted in a tenant-scoped batch.
An explicit terminal-fence acknowledgement settles the requested execution even
when another owner prevents clearing the current lease. Missing acknowledgement
or an unknown RPC result retains the obligation. Strict and compatibility renewal
groups each receive a share of their existing batch lifetime, so one contract's
failure cannot skip renewal of the other group.
Recovery runs on the current cell leader once per second with a five-second pass lifetime, batches of 32
settlements/markers, and at most eight parallel operations.

`RenewPublisherLeases` requires an existing matching owner, even if a caller
omits the compatibility flag. A queued renewal cannot restore a released owner.
The renewal job separates these owners from legacy/outage owners that use the
claim-establishing contract, sharing the batch's deadline across both calls. New
renewals carry node/cell identity and acquire sorted execution locks before
checking terminal markers, so an outage publisher may acquire its first lease
after reconnect without resurrecting an ended execution. Execution-aware close
and recovery releases record terminal markers in that same transaction before
clearing ownership. SDKs require acknowledgement of these fences for claims,
renewals and releases; older metadata-free clients retain compatibility behavior
before the schema-4 cutover. Global
abandonment markers are kept for two days, beyond request/fill lifetimes. Cell
markers use ordinary retention after global acknowledgement, with a two-day
bound if Commodore stays unreachable.

## Compatibility and rollout

The v0.3.14 expand migrations add cell transition routines/recovery columns and
Commodore's node-bound lease fields and execution markers. Runtime capability
checks require these before the new binaries serve requests. No new secrets,
GitOps values, or database relocation are required.

1. Apply expand migrations through the normal release workflow.
2. Upgrade every Commodore replica before activating new Foghorn capabilities.
   All replicas must implement lease acquire, strict renew and abandonment.
3. Upgrade Foghorn replicas in each cell. Publisher-ready capability is advertised
   only after every live replica reports schema 4. Schema 4 includes complete
   publisher configuration and DVR chapter settings. Older capability lists
   remain unchanged, so older Commodores ignore the additive readiness flag.
4. Observe schema-4 publication and local readiness. The new warm path also
   requires a capable Helmsman. A mixed cell uses the older configuration path. A schema-4 caller
   never falls back from an unimplemented lease RPC to legacy validating mutation.
5. Upgrade Helmsman. Each new authenticated control connection receives a unary
   capability. Older Helmsmen retain compatible Go transitions and synchronous
   denial cleanup through the same coordinator.

Old decoders reject unknown signed payload fields; schema activation is a
compatibility barrier, not merely a preference. The release catalog disables
rollback for Commodore and Foghorn after this cutover. Recovery must retain
strict renewal and schema-4 support; do not roll either service back alone.
Use the normal release plan/dry-run/apply workflow from the
[operator release documentation](../../website_docs/src/content/docs/operators/release-lifecycle.mdx).

## Verification and diagnosis

Central-service attempt deadlines cover individual Commodore RPCs. The composed
claim operation also reads local owner state and may retire a lapsed pending
generation, release its exact lease, and claim again; those local transitions use
the publisher's remaining operation lifetime. A local recovery error preserves
the known owner and cannot open Commodore's outage backoff or authorize outage
ingest against it. An active owner is refused without a pending-session mutation
or remote lookup for optional playback-ID event enrichment.

Confirmation with push targets persists both its admission effect and its exact
target revision in the same transaction. The PostgreSQL function uses distinct
variable names and a named conflict constraint; schema verification must execute
the nonempty push-target branch as well as no-target admission and replay.

`make verify-publisher-admission` runs ownership, capacity, idempotency,
confirmation-loss, expiry, abandonment and settlement races on PostgreSQL and
Yugabyte. `make verify-ingest-admission-wan` injects 110 and 150 ms RTT through
all physical dials of the production Yugabyte pgx exec-mode driver, with warm
pooled sockets. It checks the three SQL calls, one lease and zero configuration
validation calls; the placement test adapter isolates this coordinator test.
Its small latency sample is regression evidence, not a production SLO.

`make verify-publisher-recovery` checks bounded work with active sessions and a
retained marker backlog. `make verify-publisher-lookups` covers inactive signed
credentials and ended legacy executions. `make verify-publisher-schema` verifies
latest-tag upgrade convergence, capabilities and interrupted-upgrade completion
on PostgreSQL and Yugabyte. The plan auditor runs the JSON transitions with
verified predecessor and result state inside a rolled-back transaction.

Stack scenario 53 injects 110 ms dependency delay into both B Foghorn replicas,
then uses a single real RTMP publisher invocation per attempt. It checks the
confirmed strict-owner generation, one admission call per encoder, playable TS
through both replicas, durable release and a reconnect. Full stack scenarios cover the real placement gate,
edge WAL, source lifecycle and durable effects. Run the stack on remotedev;
production/staging verification is a separately requested rollout action.

Use tenant-scoped `frameworks cluster diagnose media --stream-id <UUID>
--tenant-id <UUID>` with the existing manifest/context flags. It reports bundle
versions/readiness, exact generations, source revisions, pending release and
abandonment markers from each service's own database without exporting payloads
or publishing credentials. The bounded-phase histogram is documented in
[metrics](../standards/metrics.md).

Database ordering must be proved on the pinned engines. See
[Yugabyte concurrency control](https://docs.yugabyte.com/stable/architecture/transactions/concurrency-control/)
and [PostgreSQL data-modifying CTE semantics](https://www.postgresql.org/docs/current/queries-with.html#QUERIES-WITH-MODIFYING).
The routines use ordered statements after locks; an unordered data-modifying
CTE is not a substitute for those visibility and capacity guarantees.
