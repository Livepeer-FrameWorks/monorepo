# Platform blocklist and operator stream moderation

One platform-wide blocklist, owned by Commodore, refuses identities and
networks that abused the platform, and operator stream actions stop or block
any tenant's stream. Each check runs in the service that owns the decision;
no service reads another service's database.

## Architecture

```
frameworks admin blocklist / tenants suspend --block / streams ...
        │ platform-operator JWT
        ▼
Commodore ── platform_blocklist (+ append-only platform_blocklist_audit)
   │         stream_operator_blocks
   │
   ├─ sign-up, email linking, wallet sign-in/sign-up/linking,
   │  API-token validation, push target / pull source /
   │  video import / playback-auth webhook writes               (checked in-process)
   ├─ media authority: operator-blocked stream → denied publish and play
   │
   ├─ ListEnforcedBlocklist (service-only) ──► blocklistcache in Foghorn and Bosun, every 15 s
   │      publisher_cidr  → PUSH_REWRITE refused, refusal reason `blocked_network`
   │      target_host     → saved push targets failed, pull sources not placed,
   │                        import sources and their redirects refused,
   │                        webhook and playback-auth connections refused
   │      referrer_host   → viewer refused at playback admission
   │
   ├─ ListWithheldAssetKeys (service-only) ──► Chandler withheld set, every 15 s
   │      withheld key → 404 unless the request carries an operator grant
   │
   └─ IsBlocked (service-only) ◄── Purser card verification (fails closed)
```

## Abuse detection hooks

Foghorn's abuse evaluator (see [lookout.md](lookout.md)) treats a stream
endpoint on a blocklisted `target_host` like a seed restream pattern: its
`Blocked` lookup is the blocklist cache. Every blocklist refusal is counted in
`foghorn_abuse_publish_refusals_total`: a refused publisher network with
reason `blocked_network` and no tenant, a publish to an operator-blocked stream
with `blocked_stream`, a refused push target, pull source or import source with
reason `blocklisted_target` and its tenant, and a viewer refused for its
referrer under the same reason with the stream's tenant. All these reasons contain
`block`, which `AbuseBlocklistRefusal` keys on.

## Entry types

| Type               | Normalized value                           | Enforced in                                                                                                                                                                                                                    |
| ------------------ | ------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `publisher_cidr`   | network (`/32`, `/128` for one address)    | Foghorn `ProcessPublisher`, before the stream key is resolved                                                                                                                                                                  |
| `signup_cidr`      | network                                    | Commodore `Register` and wallet sign-up, against gRPC metadata `x-client-ip`                                                                                                                                                   |
| `email`            | canonical mailbox (`+tag` cut, Gmail dots) | Commodore `Register`, `LinkEmail`                                                                                                                                                                                              |
| `email_domain`     | domain; subdomains match                   | Commodore `Register`, `LinkEmail`                                                                                                                                                                                              |
| `wallet_address`   | EIP-55 address                             | Commodore wallet sign-in, wallet sign-up, `LinkWallet`, `ValidateAPIToken`                                                                                                                                                     |
| `card_fingerprint` | opaque fingerprint                         | Purser card verification refuses the card; the tenant sees a generic refusal                                                                                                                                                   |
| `target_host`      | host; subdomains match, IP literals exact  | Commodore push target, pull source, video import and playback-auth webhook writes; Foghorn dispatch, import sources and playback-auth calls; Bosun endpoint writes and deliveries; platform edges, for the addresses of pushes |
| `referrer_host`    | host; subdomains match                     | Foghorn playback admission (USER_NEW and the PLAY_REWRITE policy path)                                                                                                                                                         |

`pkg/blocklist` owns parsing, normalization and matching, so the CLI, Commodore
and Foghorn agree on what a value means. An entry has a reason, the operator
who created it, an optional expiry and an optional source tenant. Adding an
existing value replaces its reason and expiry. Every insert, replace and
removal writes a `platform_blocklist_audit` row in the same transaction.

## Hit counts

`frameworks admin blocklist list` shows how often each entry refused something and when it last
did. A refusal writes nothing. Foghorn counts its refusals per entry in memory (`blocklist.HitCounter`)
and sends one `ReportBlocklistHits` batch a minute; Commodore counts its own, including the card
checks Purser asks for, and stores them once a minute. Both report again while they shut down. The
totals are in `platform_blocklist_hits`, which only the listing reads and which goes with its entry.
A batch that fails is sent again with the next one, so a report whose answer was lost can count
twice, and a process that is killed loses at most its last minute. The counts are for judging
whether an entry is still useful, not for billing or limits. Refusals by a named sign-up list or a
sign-up pause belong to no entry and are not counted here.

## Sign-up network lists

`commodore.signup_network_lists` holds named sets of networks that may not create accounts, such as
the exits of a shared anonymizing network. An operator replaces a list as a whole with
`frameworks admin blocklist signup-list set`. The same check as `signup_cidr` reads it, so it covers
email registration and new wallets and nothing else: existing accounts sign in, and API access,
publishing and playback are unaffected. A list expires after at most 7 days, so one that nobody
refreshes stops refusing. A list holds up to 20,000 networks, none wider than `/16` (IPv4) or `/32` (IPv6);
the audit records its name and size.

## Disposable mail domains

`Register` and `LinkEmail` refuse an address at a disposable-mail provider with "disposable email
addresses are not accepted". An address is refused when either check matches:

- **Domain.** The list vendored in `pkg/email/disposable` always applies. Every Commodore replica
  also downloads two published lists at start and every 24 hours, or hourly after a failure, and
  keeps them in memory. A download only adds domains. It never adds a public suffix or a large
  mailbox or alias provider, and one that is too small, too large or not a list is discarded in
  favour of the last good copy.
- **Mail server.** Many disposable domains share a few mail servers, so a domain minted today is
  refused by its MX host. `disposableMailServers` holds only hosts that serve nothing else. A lookup
  that fails or takes longer than 2 seconds refuses nobody.

Bought mailboxes at ordinary providers and self-owned domains pass both checks. The free-tier
eligibility of an existing account and the CLI's abuse report read the vendored list only, so a
downloaded entry never changes the standing of a customer who already verified a mailbox.

## Sign-up pauses

`commodore.signup_pauses` holds at most one row per sign-up method, `wallet` or `email`. While a row
is unexpired, `refuseNewAccount` refuses every new account of that method before it looks at any
network. Only `Register` and wallet sign-up call it, after they found no existing account, so
existing accounts sign in, link identities, publish and play. A read failure refuses the new
account with `Unavailable`. A pause lasts at most 24 hours and is set and lifted with
`frameworks admin signups`; each change writes a `platform_blocklist_audit` row of type
`signup_pause` in the same transaction. The refusal says that new accounts are temporarily paused.

## Refusal notice

A blocked email address, network or wallet, and a suspended account, are answered with one notice
from `pkg/refusal`. It names the support mailbox and the security policy, and never the rule that
matched. Commodore returns a typed refusal (`pkg/grpcutil/signup_refused.go`), and the service that
answers the caller renders the text, so REST, GraphQL and MCP read alike. A refused sign-up, sign-in
or link has the code `SIGNUP_REFUSED` whatever the rule was; the GraphQL sign-in and link mutations
keep their own codes. Operators change the contacts with `SUPPORT_EMAIL` and `SECURITY_POLICY_URL`, which the CLI sets to
the `/security` page under `MARKETING_PUBLIC_URL` when it is empty,
and the texts with `REFUSAL_TEXT_SIGNUP`, `REFUSAL_TEXT_ACCOUNT_SUSPENDED` and
`REFUSAL_TEXT_NETWORK`. A network text tells the caller that the network was the reason, so it is
empty by default and the sign-up text applies.

The reason is recorded for operators only. A blocklist match logs its entry and counts in
`blocklist_refusals_total`. A wallet that proved its key and was refused also logs
`refusal_reason` with its address and counts in `wallet_sign_in_refusals_total`: `wallet_blocked`,
`network_refused`, `signups_paused`, `signup_rate_limited`, `account_suspended` or
`account_inactive`.

A billing suspension is a different answer: it asks for a payment, or for a new plan when a trial
or an arranged plan ended, which a top-up does not lift.

## Shared facts and previews

`frameworks admin tenants related` compares one tenant with all others. Each service answers for
the facts it stores, over platform-operator RPCs, and returns the number of other tenants per fact:

| Fact                                      | Source                                                                             |
| ----------------------------------------- | ---------------------------------------------------------------------------------- |
| `signup_network`                          | Periscope: address prefix of the earliest sign-up, wallet link or sign-in recorded |
| `publisher_address`                       | Periscope: publisher host of stream starts, up to 90 days back                     |
| `sign_in_address`                         | Commodore: address that created a stored session                                   |
| `wallet`, `email_mailbox`, `email_domain` | Commodore: wallet identities and users                                             |
| `restream_host`                           | Commodore: host of the decrypted push target; path, key and user info are dropped  |

The RPCs return facts and counts, never a judgement of the tenant. The CLI records each read in the
operator audit.

`admin blocklist preview` and `admin blocklist signup-list preview` count existing tenants before a
block is added. Commodore matches mailboxes, mail domains and wallets, Periscope matches sign-up
networks, and Purser tells which of the matches ever completed a payment. A tier or a verification
is not a payment. Because only the /24 or /48 of a sign-up is recorded, a narrower network yields
tenants that may match, counted apart from those that do.

## Watched tenants

`commodore.tenant_watches` holds the tenants an operator observes, with a reason and an expiry of at
most 90 days. No admission, authority or billing path reads it and no tenant API returns it. Every
change writes the private operator history.

## Customer-supplied addresses

`admitCustomerAddress` in Commodore is the one check for an address the platform will connect to for
a customer. `pkg/customeraddress` names the kinds, and `customerAddressRules` holds a rule for each:

| Kind               | Account must be verified | Host is looked up on write                                |
| ------------------ | ------------------------ | --------------------------------------------------------- |
| `video_import`     | yes                      | yes; public addresses only, also on a self-hosted cluster |
| `pull_source`      | yes                      | no; the edge that pulls checks it                         |
| `push_target`      | yes                      | no; the edge that pushes checks it                        |
| `playback_webhook` | no                       | yes                                                       |

A playback webhook is open to unverified accounts because an integration is built and tested before
the account is verified, and the webhook only decides who may watch. Bosun admits the fifth kind,
`event_webhook`, with its own validation, also for unverified accounts.

The checks run in the order form, account, blocklist, lookup, so a refused account or host never
makes the platform resolve a name. A changed address passes all of them whether or not it is
enabled. Putting a stored address back to use needs a verified account; for a pull source it also
checks the blocklist again. Disabling and renaming stay open.

A failed lookup answers that the host name could not be resolved. The resolver's own error names
the platform's DNS server, so `restream.ResolutionError` keeps it out of the text and the services
log it.

`TestCustomerAddressInventory` in `api_gateway/internal/resolvers` walks the public schema and the
requests of the services the gateway calls. A URL-like input fails it until it is registered with
its kind, or with the reason why no service connects to it. It covers the GraphQL schema, the
service requests, the inputs of every MCP tool, and the JSON bodies that REST handlers bind. A field
counts when its name says that it holds an address, or when its description or comment names a URL,
a host name or an address scheme such as `rtmp://`. For a proto field only the name is read. A
request type that the scan cannot find fails the test too. Query parameters and bodies parsed by
hand are not covered.

## Enforcement rules

- **Fail closed in Commodore.** A blocklist read failure refuses the request
  with `Unavailable`. Sign-up refusals answer with the generic "registration
  is not available"; a blocked wallet answers `PermissionDenied`.
- **API tokens of blocked wallets.** `ValidateAPIToken` treats a token whose
  owner has a blocked wallet as a deactivated account, so the block reaches
  automation that never signs in again.
- **Closed tenants keep their wallets blocked.** `AdminDeactivateTenant`
  adds every wallet of the closed tenant to the blocklist before it deletes
  the wallet identities, so the wallet cannot create a new tenant.
- **Foghorn keeps the last list.** The cache starts empty and matches nothing
  until its first load; when Commodore is unreachable it keeps the last list
  it loaded and logs once. A change reaches Foghorn within 15 seconds.
- **Repeated refusals log once, then a count.** Foghorn logs the first refused
  publish per entry and network prefix at once, then one line every 5 minutes
  with the number since (`repeated`) while it goes on.
- **Blocked saved destinations.** At dispatch Foghorn fails a push target on a
  blocked host with status `failed` and reason `blocked_destination`, removes
  it from the activation, and records a pull source on a blocked host as
  `blocked_uri` without placing it.
- **Blocked addresses behind a host name.** A `target_host` entry that is an IP address also refuses
  every name that leads to it. Where the check sits depends on what connects:

  | Connection       | Made by        | Check of the address                                                                                   |
  | ---------------- | -------------- | ------------------------------------------------------------------------------------------------------ |
  | Import, redirect | Helmsman       | Each connection asks Foghorn about the address it is made to, so a changed DNS answer is refused       |
  | Webhook          | Foghorn, Bosun | Each connection, from the in-memory list                                                               |
  | Push target      | Mist           | Foghorn before dispatch; on a platform edge also Helmsman before the start and Mist at each connection |
  | Pull source      | Mist           | Foghorn before it gives the source to the edge; on a platform edge also Mist at each connection        |

  Foghorn's own lookup (`blocklistcache.Cache.BlockedTargetAddress`) happens only while the list has an
  address, takes at most two seconds, and refuses nothing when the name does not resolve there. For pushes
  Foghorn sends the blocked addresses to its edges as `ControlMessage.blocked_addresses`, once per
  connection and when the list changes. Helmsman keeps them for its next start, checks targets against
  them, and writes them into `push_denied_cidrs` of the `live` and `pull` templates beside
  `RESTREAM_DENIED_CIDRS`. For sources they are `source_denied_cidrs` of the `pull` template, without
  `RESTREAM_DENIED_CIDRS`, which is a policy for pushes. A push or pull that is already running keeps the
  list it started with and is not cut. Only nodes of official clusters get
  the addresses, because anyone can run a node of their own cluster and would read there what the
  platform blocks; such a node gets an empty list and depends on Foghorn's lookup. Host names never
  leave the platform.

  Mist compares the list with the address of every connection of a source: the first one, redirects,
  playlists, segments, keys, initialization sections, and the UDP packets that an RTSP input sends. An
  IPv6 address that embeds a blocked IPv4 address is refused too, and a list that Mist cannot read refuses
  every source. Relays between edges are excepted: Foghorn gives their DTSC URL a token with
  `pullsource.RelayTokenPrefix`, which `pullsource.Classify` refuses in a customer's URL when it is saved
  and again before Foghorn hands it out. Three gaps remain. A redirect to a blocked host _name_ whose
  address is not on the list is followed, because names are not sent to edges. A source that waits for a
  sender (`tsudp`, listening SRT or RIST) accepts one from any address; those need a cluster that allows
  private sources. And a MistServer release without this option stores the key without reading it, so there
  only Foghorn's lookup applies.

- **Blocked import sources.** Every read of an import asks Foghorn for its source. Foghorn answers a
  blocked host from the in-memory list as a refused source (`RelayResolveResponse.source_refused`), so
  an entry added after the import was queued fails it. The asset's error says that the source is not
  allowed, without the rule; the entry is in Foghorn's log. An edge that does not know the field
  reports a missing source. Before the edge connects to an address, and before it follows a redirect, it asks
  Foghorn about that address or host (`RelayResolveRequest.redirect_host`) and reuses a yes for 15
  seconds; a refusal fails the import,
  and no answer fails only the attempt. A Foghorn that does not know the field answers yes, and an
  edge that does not send it connects under the public-destination policy alone. A
  connection that an import keeps open is not asked about again.
- **Blocked webhook receivers.** `DestinationPolicy.BlockedHost` answers from the in-memory
  list, without a lookup per call. Bosun's endpoint validation and the HTTP clients of Bosun and
  of Foghorn's playback-auth webhooks ask it for the host name and for the address of each
  connection, redirect hops included. A webhook delivery to a blocked host fails permanently, and a
  playback-auth call to one denies the viewer.
- **Blocked referrers.** Playback admission compares the host of the viewer's
  Referer and Origin headers with `referrer_host` entries before any playback
  policy, so a public stream is covered too. A match denies USER_NEW and
  answers PLAY_REWRITE with the `policy_denied` refusal, never a retryable
  unavailable answer; the deny log names reason `referrer-blocked`. A request
  without either header is not matched: the headers are what the browser
  sent and a non-browser client can omit them.

## Operator stream moderation

`stream_operator_blocks` holds one row per blocked stream. A block is
enforced at three points:

1. Commodore's admission lookups (`validateStreamKey`,
   `ResolveStreamContext`) return `STREAM_KEY_REJECTION_STREAM_BLOCKED`,
   which Foghorn maps to the terminal `INGEST_ERROR_BLOCKED`.
   `AcquirePublisherLease` reads the block under the stream row lock and
   denies the lease with the same rejection reason, so a cell whose local
   authority still predates the block refuses the next publish at once.
2. `compileLiveStreamAuthority` compiles a denied authority with revision
   `operator_blocked`, and Commodore enqueues an authority refresh, so every
   media cell refuses publish and play without calling Commodore.
3. `ResolvePlaybackPolicy` refuses the stream with `PermissionDenied` for its
   owner and services and `NotFound` for anyone else.

`AdminBlockStream` then queues an ingest stop with `refresh_authority`, so the
cells hold the denied authority before the publisher is disconnected and its
reconnect is refused. `AdminStopStream` queues the stop without blocking, so
the publisher may reconnect. For a push stream both act only on a claimed
ingest. Blocking a pull stream queues the same durable ingest stop with
`pull` set: once the denied authority is published, Commodore stops the
stream by internal name on every cell that ever held it, Foghorn sends
`stop_sessions` to the node that pulls it, and Helmsman ends the `pull+`
input and its viewers. Mist starts a pull input only for a viewer, and the
next viewer is refused by the denied authority, so the input stays down. A
stop that runs after the block was lifted does nothing. `AdminStopStream`
leaves a pull input running, because the next viewer would start it again.
A tenant suspension reaches pull inputs through its tenant-wide stop, which
covers every live stream of the tenant on every cell.
Every action writes the tenant's private operator history.

## Withheld thumbnails

Chandler serves public thumbnails by asset key without per-request calls.
It polls `ListWithheldAssetKeys` every 15 seconds: an operator-blocked stream
with the clips, DVR recordings, DVR chapters and VOD assets made from it, and
every stream and asset of a suspended tenant. A DVR chapter is keyed by its
own artifact hash and found through its parent recording. A withheld key
answers 404 with `Cache-Control: no-store`.

`frameworks admin streams inspect` gets links signed by Commodore with
`pkg/assetview`: `operator_view=<expiry>.<hmac>`, keyed from the shared
service token, bound to the asset key and valid for 15 minutes. Chandler
serves a withheld asset with a valid grant as `private, no-store`.

## Tenant containment

`frameworks admin tenants contain` takes away what one tenant can still use. The CLI only
orchestrates: each service reads and changes its own part through operator RPCs that need a
platform-operator JWT and a reason.

| Service       | Reads                                                                  | Changes                                                                                               |
| ------------- | ---------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------- |
| Commodore     | `AdminGetTenantContainment`, streams, API tokens, enabled push targets | suspension, sessions, API tokens, signing keys, stream blocks, push targets                           |
| Bosun         | `DiagnoseWebhooks`                                                     | `AdminDisableTenantWebhookEndpoint`                                                                   |
| Quartermaster | `AdminGetTenantInfrastructure`                                         | enrollment tokens, invites, clusters; `AdminAuthorizeTenantNodeEviction` before the CLI evicts a node |

- A change runs the same transaction as the tenant's own revocation, so it emits the same events
  and cache invalidations. The operator's reason is written in that transaction to a private audit
  table (`operator_account_audit`, `operator_tenant_audit`) and never to an event.
- Commodore refuses the system tenant and a tenant with an active platform operator, and
  Quartermaster refuses the system tenant and platform-owned clusters. Bosun knows neither, so the
  CLI does not start without Commodore's answer and stops when the suspension is refused.
- Quartermaster deletes a revoked enrollment token. Its metadata, without the hash, stays in the
  audit row.
- An evicted node is terminal also when its cluster is already inactive, because deactivating a
  cluster leaves the credentials of its nodes in place.
- Unsuspending writes only the suspension, so it restores none of this.

## Key Files

- `pkg/blocklist/` - types, normalization, matching, snapshot
- `pkg/email/disposable*.go`, `api_control/internal/grpc/disposable_email.go` - disposable mail domains
- `pkg/assetview/` - operator view grants for withheld thumbnails
- `api_control/internal/grpc/platform_blocklist.go` - store, admin RPCs, Commodore checks
- `pkg/refusal/`, `pkg/grpcutil/public_refusal.go` - the notice a refused caller reads
- `api_control/internal/grpc/sign_in_refusal.go` - refused sign-ins and their logged reason
- `pkg/blocklist/hits.go`, `api_control/internal/grpc/blocklist_hits.go` - refusals per entry
- `api_control/internal/grpc/signup_pauses.go` - pauses and the check every new account passes
- `api_control/internal/grpc/shared_account_facts.go` - account facts and account block previews
- `api_control/internal/grpc/tenant_watches.go` - watched tenants
- `api_analytics_query/internal/grpc/shared_address_facts.go` - address facts and network previews
- `api_billing/internal/grpc/paid_tenants.go` - which tenants ever paid
- `api_control/internal/grpc/stream_moderation.go` - stop, block, unblock, inspect, withheld keys
- `api_control/internal/grpc/ingest_stop_api.go` - the durable ingest stop, including a blocked pull input
- `api_balancing/internal/triggers/playback_auth.go` - referrer host refusal at playback admission
- `pkg/blocklistcache/` - the cached copy in Foghorn and Bosun
- `pkg/restream/policy.go`, `pkg/restream/client.go` - blocked webhook receivers
- `pkg/customeraddress/`, `api_control/internal/grpc/customer_address.go` - kinds of customer address and their rules
- `api_balancing/internal/control/relay_resolve.go`, `api_sidecar/internal/relay/tenant_source.go` - import sources and redirects
- `api_balancing/internal/triggers/processor.go` - publisher, push target and pull source checks
- `api_assets/internal/withheld/` and `api_assets/internal/handlers/assets.go` - Chandler withholding
- `cli/cmd/admin_abuse.go`, `admin_signup_networks.go`, `admin_blocklist_preview.go`, `admin_signups.go`,
  `admin_tenants_related.go`, `admin_tenants_watch.go` - operator commands

## Gotchas

- `referrer_host` stops embeds on a blocked site in browsers, which send the
  page's Referer or Origin. A client that strips both headers is not refused.
- Card verification asks `IsBlocked` for every saved card. When Commodore
  cannot answer, the attempt fails and Stripe's webhook retries it; the card
  never verifies the tenant unchecked. `tenants suspend --block` reads the
  tenant's verified card fingerprints from Purser
  (`AdminListTenantCardFingerprints`, operators and services only) and blocks
  them.
- Posters are served `public, max-age=30`, and nothing in the platform purges
  a CDN: `POST /internal/assets/cache/invalidate` clears only Chandler's own
  memory cache, which the withheld check runs before anyway. A CDN in front of
  Chandler can serve a poster it already holds for up to 30 seconds after
  Chandler withholds it, so up to 45 seconds after the block or suspension
  with the 15-second poll. Sprites are `public, no-cache`, so a CDN revalidates
  them and gets the 404 at once.
- Chandler, Foghorn and Bosun enforce nothing before their first successful poll.
