# Mist trigger contract

FrameWorks installs eighteen MistServer triggers through Helmsman. Six are synchronous decisions; twelve are asynchronous events. Mist owns transport and applies an explicit outcome. Helmsman and Foghorn own routing, admission, tenant policy, local durability, and side effects.

This contract is specific to the FrameWorks Mist fork. Mist and Helmsman are deployed as a coordinated media-node change; there is no trigger protocol version or negotiation field.

The ingest-generation liveness backstop also depends on the fork's
`active_streams.sourcepids` array. Unforked or older Mist may omit it or return
`null`; Helmsman permanently treats that shape as non-authoritative and
fail-open for reaping while counting it for operations. Such a node can still
serve, but lost publisher-close convergence then depends on the other session
and placement reapers rather than the PID inventory path.

## Synchronous outcomes

An HTTP handler returns an optional `X-Mist-Trigger-Action` header and an optional `X-Mist-Trigger-Reason`. The action is one of:

| Action           | Meaning                                                                                       |
| ---------------- | --------------------------------------------------------------------------------------------- |
| `value`          | Use the response body as the trigger value.                                                   |
| `deny`           | Reject the operation. The body is not used as a stream name, source, process list, or target. |
| `keep`           | Keep the value that existed immediately before this handler ran.                              |
| `offline`        | Report a terminal source-offline result. Valid only for `STREAM_SOURCE`.                      |
| `use-configured` | Use the configured source or process list. Valid for `STREAM_SOURCE` and `STREAM_PROCESS`.    |

A successful response without the header retains Mist's legacy body interpretation. `STREAM_SOURCE` also retains the existing `offline:<reason>` response-body form for executable handlers and older HTTP handlers.

A blank handler, connection failure, timeout, non-2xx response, unknown action, or action invalid for the trigger is a handler failure. Mist applies that trigger entry's configured `onfail` action. This is separate from an authoritative `200` + `deny`: the former says the handler could not decide; the latter is a business decision.

Mist keeps its existing HTTP attempt behavior and five-second response deadline. Helmsman's ordinary blocking deadline is four seconds and follows the incoming HTTP request context, leaving time to return a typed result within Mist's attempt. Within that single budget Helmsman may make at most three control-stream delivery attempts, including bounded reconnect grace; those attempts do not extend Mist's deadline and are not Mist trigger configuration. The internal `STREAM_LIFECYCLE` reconciliation call uses a separate 30-second control-path budget. There is no per-trigger Mist timeout or retry configuration.

A Foghorn restart stays inside that budget. On shutdown Foghorn holds the health of the nodes connected to it for the reconnect window (they are healthy and about to reconnect, so they are neither marked unhealthy nor withdrawn from DNS), closes its listeners, tells each node it is going away, keeps answering the requests already in flight for up to three seconds, and only then ends the streams and stops its trigger processor. Helmsman, on that notice, sends nothing more on the stream — a new blocking trigger waits in the reconnect grace like through any reconnect, everything else goes to its outbox — lets in-flight requests be answered, and redials within a quarter of a second, then about once a second for twenty seconds instead of backing off. The address resolves to the rest of the cell because the instance that sent the notice has already closed its listener; in a cell of one it is the same instance coming back. A Helmsman that predates the notice ignores it and reconnects when the stream ends.

Multiple matching handlers run in order. `keep` restores the value from immediately before that handler, and `deny` is terminal. Missing trigger configuration is different from a failed handler: Mist skips the trigger entirely. Helmsman's drift reconciler therefore compares and repairs the full definition of all eighteen managed entries, not only their fallback values.

The checked-in `infrastructure/mistserver.conf` is a read-only development seed, not the trigger source of truth. Development compose mounts it at `/etc/frameworks/mistserver.seed.conf`, and the edge copies it to its runtime config on first boot. Native production installs render only the Mist controller bootstrap into `/etc/mistserver.conf`; in both deployment modes Helmsman's `desiredTriggers()` owns and continuously reconciles the complete trigger definitions through the Mist API.

## Who may call a trigger handler

Helmsman forwards every trigger to Foghorn as this node's own, so a request that only comes from the same machine is not enough: any program on the node that can be made to send a request reaches loopback. Helmsman (`api_sidecar/internal/localauth`) therefore keeps a local secret and gives Mist a token derived from it.

- **Secret.** Helmsman creates 32 random bytes in `local-auth` in its state directory (`HELMSMAN_STATE_DIR`), readable by its owner only, and reuses them on every start. The file holds the management token. The trigger token is an HMAC of it, so whoever learns the trigger token cannot command Helmsman.
- **Trigger URLs.** `desiredTriggers()` adds the trigger token as `?k=<token>`. Mist sends the query with the first request of every trigger. It sends URL credentials only after a `401`, which it never reads for an asynchronous trigger, so credentials in the URL would lose those. A Helmsman without this check ignores the query, so a rollback works with the URLs it finds and then writes its own.
- **Check.** One in-memory comparison per call. A wrong or missing token gets `403`, and so does a call that crossed a reverse proxy, token or not.
- **Mist logs the URL.** `Triggers::runTrigger` logs the whole handler URL at log level 4, which Helmsman configures, so the trigger token is in Mist's own log and in its configuration. Helmsman replaces it in every payload before a handler reads it, because `PUSH_END` carries the last log lines of the push.

Calls without the token are accepted while Mist may still have URLs without it:

1. Every Helmsman starts accepting them, and reads Mist's configuration when it reconciles its stored `ConfigSeed`.
2. If a managed trigger differs from the desired one, it keeps accepting, removes `local-auth.mist-confirmed`, and writes the URLs with the token.
3. Once Mist's configuration has every desired trigger, a minute passes for calls that started with an older URL (Mist sends a trigger up to five times and waits five seconds each time). Then Helmsman writes `local-auth.mist-confirmed` and refuses calls without the token.
4. A later start skips that minute when the record exists, belongs to the current token, and Mist's configuration has the token.

Nothing on disk says that calls without the token are accepted, and the record alone never makes Helmsman refuse them, so a crash at any step only repeats the steps. A node that has never received a `ConfigSeed` does not manage Mist's triggers and keeps accepting. When Mist's configuration is replaced while Helmsman refuses such calls, the first refused call makes it read the configuration at once (at most every five seconds) and start again at step 2; that first call is lost.

`helmsman_local_auth_old_triggers_accepted` is `1` while calls without the token are accepted; [refusals](../standards/metrics.md#helmsman-local-callers) are counted by route.

The artifact relay (`/internal/artifact`) does not take a token from Mist. A relay URL is a stream source: Foghorn builds and stores it, Mist reports it for active streams and passes it to its input processes on their command line. A local caller can read an artifact whose hash it knows and store a valid `.dtsh` index for it; peers need a grant from Foghorn.

## Blocking trigger matrix

| Trigger           | Purpose                                                                                    | Successful actions                           | `onfail`  | Important call-site behavior                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| ----------------- | ------------------------------------------------------------------------------------------ | -------------------------------------------- | --------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `PUSH_REWRITE`    | Authenticate and admit an ingest; rewrite to its runtime stream.                           | `value`, `deny`, `keep`                      | `deny`    | `value` is sanitized and becomes the pushed stream name. No admission answer means no ingest.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `PLAY_REWRITE`    | Resolve a public playback ID and apply resolve-time policy/accounting.                     | `value`, `deny`, `keep`                      | `deny`    | `deny` ends playback immediately. There is no unresolved sentinel. A literal `true` is a stream name, not a permission grant.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `STREAM_SOURCE`   | Select a concrete source, use configured source, or report offline.                        | `value`, `offline`, `use-configured`, `keep` | `offline` | `offline` sets Mist's stream-offline state and reports the reason; it is not attempted as a source URI.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `STREAM_PROCESS`  | Supply per-instance process JSON or use configured processes.                              | `value`, `use-configured`, `keep`            | `keep`    | Resolution remains one-shot. Helmsman durably persists the dispatched job's JSON before activating `processing+<hash>` and reloads it on restart. A newly dispatched job without policy fails before activation; it is not polled.                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `PUSH_OUT_START`  | Record/enrich an outbound push start while preserving its target.                          | `value`, `deny`, `keep`                      | `keep`    | A Helmsman failure does not replace the target with a fallback string or kill multistreaming.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `USER_NEW`        | Authorize and register a viewer session.                                                   | `value`, `deny`                              | `deny`    | Mist consumes this as a boolean admission decision. A valid Mist output JWT bypasses `USER_NEW` by Mist design; FrameWorks does not currently configure that JWK path.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `PROCESS_REPLACE` | Replace a process that exited unrecoverably on a `live+`, `pull+` or `processing+` buffer. | `value`                                      | none      | Helmsman answers locally, without a Foghorn round trip. On live/pull buffers, a failed `Livepeer` process gets its locally admitted MistProcAV ladder. A `processing+` buffer gets `[]`: its job admits the local ladder and restarts the source. Every other process gets `[]` and stays disabled. A busy live replacement returns an object with `wait_reason` and `retry_after_ms`, keeping admission queued; Mist retries it on a capacity-release notification and a bounded timer. Empty arrays remain terminal, and replacement processes cannot form replacement loops. Helmsman then reports `stream_transcode_degraded` to Foghorn, which logs it, counts it, and stamps the live ingest session. |

`defaultStream` is downstream stream-boot fallback configuration. It is not trigger failure policy, and FrameWorks does not use it to resolve failed `PLAY_REWRITE` decisions.

## FrameWorks response path

Foghorn returns a typed `MistTriggerResponse` to Helmsman. `action` is authoritative; the legacy `abort` field remains a compatibility alias for `deny`. Internal failures return a non-2xx HTTP response from Helmsman so Mist applies `onfail`. Successful empty values are never guessed generically: Foghorn maps them by trigger to `deny`, `keep`, or `use-configured`.

Mist supplies `X-Trigger-UUID` and `X-Trigger-UnixMillis`. Helmsman captures them on the common trigger envelope. For blocking mutations, Foghorn coalesces and replays a completed business result by `(authenticated node ID, trigger type, trigger UUID)` for ten minutes. Completed results include both approvals and terminal business denials; replaying the denial prevents a retry from repeating mutation side effects. A `DUPLICATE_INGEST` denial is not kept: it holds only while the other publisher does, and Helmsman asks again under the same UUID after it ended a [silent publisher](publisher-admission.md#silent-publishers). Retryable handler and infrastructure failures wake concurrent waiters but are removed immediately, so a later delivery with the same UUID re-enters the handler. Error disposition is explicit when the public error code is necessarily broad: deterministic internal outcomes such as missing trigger identity, an already-ended connector, or supersession before projection are marked terminal, while storage, transport, and downstream failures remain retryable. A non-owner waiting on an in-flight replay entry also observes its control-stream context, so a disconnected caller does not remain parked behind a wedged owner. The replay cache is process-local; it is not an exactly-once guarantee across a Foghorn failover.

`PLAY_REWRITE`, `USER_NEW` and `STREAM_SOURCE` are current admission/source reads, not entries in that mutation replay cache. Every delivery rechecks authority, including a retry with the same UUID. The authenticated node registration must remain current before and after the decision. Existing session/correlation identifiers deduplicate viewer accounting independently of permission.

Helmsman never replays a stream-name mapping: a previous result for the same name carries neither this viewer's geography nor current policy permission. It answers `PLAY_REWRITE` itself only for a session Foghorn admitted on this edge (the request carries that session's token from its address, for its stream and protocol) and only under the stream's unexpired playback grant, which Foghorn issues from signed authority; see [edge playback grants](viewer-routing.md#edge-playback-grants). A new session goes to Foghorn. When no Foghorn can decide, a new session of a public or JWT stream is checked against the held grant, and any other new session returns unavailable, so Mist applies `onfail: deny`. An edge without a grant has no authority of its own.

## Asynchronous triggers

Mist sends `sync:false` triggers and returns after writing the request body. It does not read the HTTP status or body, so a Helmsman `503` is diagnostic and cannot make Mist retry.

| Trigger                               | Role                          | FrameWorks delivery after acceptance                                                                                  |
| ------------------------------------- | ----------------------------- | --------------------------------------------------------------------------------------------------------------------- |
| `PUSH_END`                            | Final outbound-push facts     | Managed live restreams become a URI-free `RESTREAM_STATUS_FINAL` WAL record; other pushes use the generic durable WAL |
| `PUSH_INPUT_CLOSE`                    | Final ingest-connector facts  | Durable Helmsman WAL                                                                                                  |
| `USER_END`                            | Final viewer-session facts    | Durable Helmsman WAL                                                                                                  |
| `STREAM_END`                          | Final stream-session facts    | Durable Helmsman WAL                                                                                                  |
| `RECORDING_END`                       | Final recording facts         | Durable Helmsman WAL                                                                                                  |
| `RECORDING_SEGMENT`                   | Final recording-segment facts | Durable Helmsman WAL                                                                                                  |
| `LIVEPEER_SEGMENT_COMPLETE`           | Livepeer processing usage     | Durable Helmsman WAL                                                                                                  |
| `PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE` | AV processing usage           | Durable Helmsman WAL, one event per process output per 10 s window                                                    |
| `STREAM_BUFFER`                       | Stream health/state           | Best effort                                                                                                           |
| `LIVE_TRACK_LIST`                     | Track inventory               | Best effort                                                                                                           |
| `THUMBNAIL_UPDATED`                   | Thumbnail update              | Best effort                                                                                                           |
| `PROCESS_EXIT`                        | Process exit signal           | Best effort; configured with `streams: ["live+", "pull+", "processing+"]`; see below                                  |

For the eight durable trigger classes, durability begins only after Helmsman fsyncs the local WAL row. Managed live-restream `PUSH_END` is parsed and replaced with a sanitized `RESTREAM_STATUS_FINAL` before that write; malformed or unmapped live-restream bodies are never copied into the WAL. Foghorn acknowledges after Decklog's Kafka publish commits; Helmsman retains and replays the row until that acknowledgement. See [Trigger durability](trigger-durability.md).

`PROCESS_EXIT` is the only asynchronous entry in this table with a stream
filter: it covers the stream families that run FrameWorks processes. Exits on a
`processing+` stream are routed to that job's in-memory listener; a missing
listener or a full queue is logged and counted. Exits on `live+` and `pull+`
streams are logged as telemetry with their status and reason.

Managed outbound status is correlated locally to target ID and the source-generation/target-revision fence before it leaves Helmsman. Final facts contain bounded state/reason fields, duration, and an explicitly observed byte total, never target URI or Mist log text. Malformed `PUSH_END` is rejected without retaining its raw body because an unparsed body may contain destination credentials.

## Tenant authority and outages

Control-plane unavailability is not a healthy billing verdict, but it also does
not invalidate still-valid local authority. Commodore compiles Quartermaster,
Purser, and object state into signed, versioned tenant and media-object
envelopes. Foghorn verifies and persists them before serving. `PLAY_REWRITE`,
`USER_NEW`, `PUSH_REWRITE`, and `STREAM_SOURCE` use those projections once their
rollout marker is ready; a marked denial, tombstone, hard expiry, invalid
signature, or unavailable required secret never falls back to a central allow.

Purser and Quartermaster changes create durable refresh outboxes. Signed
replacement delivery, rather than the legacy `{tenant_id, reason}` cache
invalidation, advances local authority. The compatibility invalidation signal
may clear old connected caches during a mixed-version rollout, but cannot delete
or extend a signed projection. Soft-expired authority continues locally while a
background refresh is requested; only hard expiry ends its authority. See
[Media-cluster authority and autonomy](media-authority.md) for validity,
distribution, restart, key, and outage semantics.

## Configuration limits

Mist stores trigger handler URLs and legacy default strings in 128-byte shared-memory fields, so configured values must fit within 127 bytes. The trigger shared-memory page is created with a 32 KiB capacity; readers map the existing object's actual size with `fstat`. The apparent 8 KiB constructor argument on the reader is therefore not a reader/writer mismatch and is not part of this change.

## Configuration ownership and deployment

Helmsman is the authority for the complete managed trigger set. It applies the set after receiving a Foghorn config seed, saves it through the Mist API, and repairs missing or drifted entries every 30 seconds.

The tracked `infrastructure/mistserver.conf` is only the dev compose seed, mounted read-only and copied into the edge's `/etc/frameworks` volume when that volume has no Mist config; production deployment does not use it. Native Linux provisioning preserves `/etc/mistserver.conf` while seeding the controller bind settings. The production edge container seeds a minimal `/etc/frameworks/mistserver.conf` inside its persistent `frameworks_etc` volume. In both production shapes, the full stream and trigger configuration arrives from Helmsman's runtime reconciliation rather than an Ansible trigger template.
