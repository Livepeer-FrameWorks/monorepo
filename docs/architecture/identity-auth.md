# Identity and authentication

Commodore owns users, interactive sign-ins, refresh-token chains, wallet
identities and account recovery. Bridge exposes HTTP and GraphQL authentication
and passes verified identity to service clients. Tenant roles and the separate
platform-operator grant come from signed claims; a tenant owner is not a
platform operator.

## Credential types

| Credential                | Lifetime                                               | State and authority                                                                                                                          |
| ------------------------- | ------------------------------------------------------ | -------------------------------------------------------------------------------------------------------------------------------------------- |
| Interactive access JWT    | Up to 15 minutes                                       | Names a Commodore `auth_sessions` row with `sid`; retains the original `auth_time`                                                           |
| Interactive refresh token | 30-day idle limit, bounded by the session maximum      | Opaque secret stored as a SHA-256 hash; one session owns the rotation chain                                                                  |
| API token                 | Token-specific                                         | Validated against its owner; internal RPC delegation has its own audience and short lifetime                                                 |
| Wallet bearer handoff     | 15 minutes, no refresh                                 | Bridge audience, linked wallet and active owner required; creates no session or refresh rows                                                 |
| Internal wallet assertion | At most one minute and no later than the bearer expiry | Single service audience and a fresh, one-use JTI; no platform-operator grant                                                                 |
| Operator read token       | Set at creation, at most 90 days                       | SHA-256 hash in `commodore.operator_read_tokens`; accepted only by Bridge's `GET /v1/admin/activity`; ends with its creator's operator grant |
| Service credential        | Service configuration                                  | Service-only RPC authorization; never treated as a user's interactive sign-in                                                                |

Browsers have a 90-day absolute session maximum. CLI and Mac tray sessions have
a 180-day maximum. Unknown sessions adopted from legacy refresh chains use the
conservative 90-day maximum. Android is not an implemented client.

Commodore verifies wallet proofs through `VerifyWalletAuth`; Bridge then mints
the MCP handoff with `GenerateWalletBearerJWT`, using its existing JWT signing
secret. This programmatic bearer has no `sid` or refresh token. The proof sets the
user's `last_login_at` but writes no sign-in event. The bearer is separate
from Commodore's interactive issuer and can be ended early by the user-wide
revocation cutoff, account deactivation or wallet unlinking.

## Interactive issuance

Password login, explicit wallet login, PKCE exchange and approved device-code
pickup all use `issueUserSessionTx`. The issuer locks the user, reads current
account state, enforces the 100-live-session limit and writes the session,
refresh hash, sign-in event and the user's `last_login_at` in one transaction. At the limit it revokes the
oldest idle session. Password login also rechecks the verified password hash
under that lock so a concurrent reset cannot turn an old proof into a new
session. Wallet issuance resolves the verified address to its owned identity
under the same lock; an unlinked wallet cannot finish a stale sign-in proof.

`auth_sessions` is scoped by `(tenant_id, user_id, id)`. It records the client,
authentication method, device label, client version, IP and user agent, original
creation time, last refresh, idle expiry, absolute expiry and revocation reason.
The refresh-token foreign key includes the complete owner. Database time bounds
new deadlines, including when the application clock runs ahead or a transaction
waits for a lock. Access-token expiry never extends past the session deadline.

Issuance samples at most 120 live rows. At the limit it rolls back the grant
transaction, then commits owner-locked cleanup steps before replaying the
credential check and issuance. Each step reads at most 20 unrevoked LRU
candidates through the owner index. It marks already-expired candidates terminal
at their original deadline, using the same database clock as the live count,
without emitting active-session revocations. This progress survives cancellation
and prevents old expired history from turning a bounded eviction into a scan.
Live candidates receive named revocation and mixed-version refresh-family cleanup,
without a user-wide cutoff. A transaction changes at most 20 candidate rows.
Cancellation preserves the unconsumed grant; retry continues from committed
cleanup. A legacy refresh that creates a session uses the same cap and cleanup
budget. The credential being adopted is excluded from eviction, and its original
sign-in time and absolute expiry remain intact.

After attaching legacy refresh families, the backfill walks users through an
explicit range index on their IDs and normalizes caps with the same cleanup.
It checkpoints only completed owners; new unassigned heads reset that pass.
The shared named revocation and refresh-family finalizer serves RPCs and
migration work, with the migration recorded as a service actor. Verification
checks the cap using bounded owner reads, and dry-run reports a bounded
read-only preview instead of treating “no unassigned heads” as completion.

Device-code grants persist bounded device label, client/platform version, source IP
and user agent when the native client starts the request. Authenticated lookup
returns that original metadata and its creation/expiry times for consent.
Redemption inherits the stored values; later polls and browser approval do not
replace them. Older pending grants without metadata keep generic client labels
and unknown addresses rather than attributing the polling request.

Before opening browser approval, a current tray calls Bridge's anonymous
`/auth/authorize/start`. Bridge signs its observed native address, user agent,
device label and version together with the exact client, loopback redirect,
S256 challenge, scope and state. The two-part context expires after five minutes;
it carries no user identity, cannot authenticate an API request and creates no
session or refresh rows. HMAC domain separation keeps it distinct from JWTs and
other proofs signed with Bridge's existing signing secret.

Authenticated `/auth/authorize/lookup` verifies that context for consent display.
Completion refuses changed bindings or an expired context and forwards the
original native metadata while retaining the browser JWT's user and tenant.
Commodore stores approved metadata on the authorization code and inherits it on
exchange, so redemption cannot replace what was approved. Older trays retain
legacy PKCE approval without verified native provenance; a current tray falls
back to that flow only when the Bridge lacks the start endpoint (404/405/501).
Rejections, redirects, malformed success and outages do not select fallback.

Bridge captures request IP using its trusted-proxy configuration. Client labels,
versions and user agents are bounded display hints and grant no authority.
Binary gRPC metadata preserves Unicode without using gRPC's own user-agent as
the end user's browser identity.

## Browser cookies

Session cookies have no `Domain` attribute: browsers send them to the Bridge host
only. Customers run edges on names below the platform domain, so a cookie for the
parent domain would hand a session to their machines. Sign-in, refresh and
sign-out expire the parent-domain cookies of releases before v0.3.23, on the
domain in `COOKIE_DOMAIN`. The web application's own server receives no session
cookie and renders signed-out pages; the browser loads account data from Bridge.

A host below the platform domain can still plant a parent-domain cookie with the
same name. The tokens are therefore also stored as `__Host-access_token` and
`__Host-refresh_token`, which browsers accept only from Bridge itself. v0.3.23
reads and writes only the plain names, so both are written, and `pkg/auth`
selects the session from the headers: when the `__Host-` refresh token equals a
plain one, or no plain one exists, the `__Host-` pair counts; otherwise v0.3.23
wrote last and the plain names count. Several different plain refresh tokens
without a match are never spent. `POST /auth/refresh` expires the parent-domain
ones and answers 503 `SESSION_COOKIE_CONFLICT`, and the client asks again.
Browsers reject `__Host-` cookies over plain HTTP, so development uses the plain
names alone.

The plain names protect rollback, not the session. They can be dropped once no
v0.3.23 replica has run for 30 days, the lifetime of the refresh cookie. Until
then a planted cookie can still sign in a visitor who has no session.

## Writes from other websites

Pages on customers' edges are same-site with Bridge, so `SameSite=Lax` cookies
accompany their requests. Every write under `/auth`, and writes with cookies to
`/graphql`, `/v1/admin/platform-issues` and Skipper's API, are refused with 403
`ORIGIN_NOT_ALLOWED` when `Origin` or `Sec-Fetch-Site` shows another website.
Only exact `ALLOWED_ORIGINS` entries count; wildcard entries apply to CORS
alone. Requests with neither header come from native clients and pass, as do
requests with a bearer token.

## Rotation

Native clients send a JSON refresh grant to `POST /auth/oauth/token`; browsers
use the HttpOnly-cookie `POST /auth/refresh` path. Native responses are
`no-store` and do not change browser cookies. A definitive rejection is
`invalid_grant`; service failures and concurrent rotation losers are retryable.

Refresh locks the owner and presented token, resolves or adopts its named
session, verifies the session and account, and rotates within one transaction.
Every successor keeps the same `sid` and original `auth_time`. A grace replay
returns a retryable error without creating another head or clearing the winning
client's credentials. After the ten-minute grace period, an unused successor
can be retired and replaced to recover a lost response. Reuse of a token whose
successor has been used revokes that session only.

Runtime adoption and the release data migration preserve the oldest available
creation time in a legacy chain. A successor written without `sid` inherits an
existing predecessor's session rather than restarting its maximum age.

## Revocation

`UserService` provides self-service `ListSessions`, `RenameSession`,
`RevokeSession` and `RevokeOtherSessions`. These require an interactive JWT;
API tokens, wallet handoff bearers and service credentials cannot manage a
user's interactive sessions. The owner always comes from verified context,
including for platform operators. Logout revokes the current named session.

GraphQL exposes `authSessionsConnection(first, after)`, `renameAuthSession`,
`revokeAuthSession`, `revokeOtherAuthSessions` and `changePassword`. The
connection accepts 1–100 rows and returns only the caller's live sessions.
Addresses are masked to three IPv4 octets or an IPv6 /48; a configured local
`GEOIP_MMDB_PATH` supplies optional city/country display. Full addresses and raw
user agents are not exposed. Revoking the presented session returns
`current: true` so clients can discard its credentials.

Revoke-others, password change and email linking require the presented named
session to be preserved. Legacy JWTs without `sid` receive a typed
`SESSION_REFRESH_REQUIRED` validation result before an RPC; clients renew once
and retry. Programmatic credentials receive an authentication refusal.

`ChangePassword` requires an interactive named session and proof of the current
password. It rechecks that proof under the owner lock, changes the password,
invalidates outstanding password-reset tokens and revokes other sessions in one
transaction. The current access token and refresh family remain usable, including
a sid-less successor written by an older issuer. A concurrent password change
cannot reuse a proof against the previous hash. Failed revocation-event storage
rolls the credential change and revocations back together.

`LinkEmail` records the address and password an interactive wallet-only account
wants to sign in with in `commodore.email_link_requests` and queues the mail in
the same transaction. The account does not change, no session ends and the
address is not reserved: its owner can still register it. The outbox worker
mails a confirmation link to the address, or a notice to its owner when it
belongs to another account; the caller gets the same answer either way. A newer
request replaces the previous one, an account can make five per day, and a
request expires 24 hours after its last mail.

Opening the link (`VerifyEmail`) applies the request under the owner lock in one
transaction: it sets the verified address and the password, invalidates reset
proofs, preserves the session that made the request and its legacy refresh
successor, and revokes the other sessions. It is refused as an invalid link when
the address was taken meanwhile, the account already has an address, or the
requesting session was revoked other than by signing out or expiring. A failure
to store the revocation event rolls everything back.

Named revocation deletes only the connected refresh family and emits
`auth_session.revoked`. It locks existing chain rows before deleting, then uses
a fresh statement snapshot to include an in-flight older issuer's sid-less
successor. Deletion makes older issuers return an invalid grant instead of
misinterpreting an explicit sign-out as account-wide token theft.

Password reset and account deactivation retain the user-wide cutoff and
`user.sessions_revoked` event. They also revoke named session rows. Global
refresh invalidation waits for old rotations before its mutation; the cutoff
uses wall-clock time after that wait, rather than transaction-start time.
This rejects access minted by an old rotation while the reset was waiting.

New Bridges opt into named revocation backfill. Older Bridges receive only
user-wide events; a named revocation never becomes an account-wide sign-out
through an older event consumer. Bridge caches use the full owner and session
ID, and close only matching WebSockets for named revocation.

Named cache entries remain for a full access-token lifetime plus clock leeway
after receipt. A transaction-start revocation timestamp can precede issuance
while the revoker waits for a lock; eviction must not let a still-verifiable
token work again. User-wide cutoffs keep their actual issue-time boundary so
later legitimate sign-ins survive delayed delivery.

Bridge authentication and network diagnostics, Foghorn internal HTTP, Skipper's
gRPC/REST/notification MCP paths, Foghorn's node-control and diagnosis gRPC
methods that accept a user JWT, and the raw interactive gRPC ingresses in
Quartermaster, Purser, Periscope Query, Signalman, Bosun and Lookout each use
replica-local `auth.SessionRevocations`. Validating an access JWT does not make
a Commodore RPC or load a missing session from the database. Commodore retains
its own in-process account/session checks for authoritative operations. Service
tokens, audience-bound delegation and wallet bearer verification keep their
credential-specific rules.

The shared `pkg/sessionrevocations` projection receives backend revocations from
Kafka's typed internal `domain.events` contract. Each backend replica assigns all
relevant local and mirrored partitions independently; it neither joins a shared
business consumer group nor resumes another process's committed offsets.
Commodore remains the authority, and Decklog remains the event publisher.
Signalman is not a backend authentication dependency. Signalman applies its own
Kafka revocations locally; Bridge retains its confirmed Signalman subscription
for client socket closures and its shared recovery snapshot lifecycle.

A backend first captures the live partition boundary, starts applying events,
and merges a complete Commodore recovery snapshot. It catches up through a
newly observed partition boundary before confirming that snapshot. Named and
user-wide revocations merge monotonically, including duplicates from mirrors.
Reconnection re-establishes the boundary and requests another snapshot. An empty
process never treats an old committed consumer offset as restored cache state.

Snapshots start at boot or source establishment, on reconnection, and on a
jittered one-minute reconciliation interval. They request named revocations with
`include_auth_sessions`, cover access-token lifetime plus clock leeway, and require
`auth_sessions_included=true`. Older authorities cannot establish named-session
coverage. Failed snapshots retry in the background; confirmed source reconnection
can wake recovery immediately.

An unhydrated interactive projection returns Unavailable without making a
request-time authority RPC. A successful snapshot authorizes use of that local
projection for at most two minutes from the start of its read, not its receipt.
This is the authority-freshness contract, independent of RPC execution deadlines.
Background failures preserve learned revocations and a still-fresh completed
snapshot. Once freshness expires, otherwise valid interactive credentials receive
Unavailable until recovery; known revoked credentials remain Unauthenticated.
HTTP entrypoints return 503 for unavailable session state, preserving credentials
rather than treating a transient projection failure as logout. Issuance, refresh
and identity mutations retain Commodore's authoritative checks. Service and
delegated credentials retain their separate authentication rules.

GraphQL WebSocket initialization uses retryable close code 1013 when the
projection is unavailable. An existing socket whose projection becomes stale
also closes with 1013 at its next credential recheck, preserving the distinction
between unavailable authority state and revoked credentials. Fresh projections
continue covering temporary authority RPC errors; known revocations still close
matching sockets with 4403.

Interactive gRPC streams end at JWT expiry and recheck the same local projection
every thirty seconds. A known revocation ends a stream with Unauthenticated;
unhydrated or stale authority state ends it with Unavailable. Signalman's idle
Subscribe handler observes cancellation without waiting for a message. Explicit
`ValidateSession` clients continue requiring `session_state_checked` proof.

Backend deployments require both Commodore snapshot connectivity and Kafka
connectivity to their selected regional or aggregator brokers. The CLI derives
`AUTH_REVOCATION_KAFKA_BROKERS`, mirror prefixes and mesh peers from the manifest;
use a CLI containing this projection support when deploying these binaries.
`cluster doctor` checks each backend replica's event-source establishment,
complete snapshot status and projection readiness separately from ordinary
service health. A working snapshot fallback cannot hide a disconnected source.

## The tenant of an internal request

Internal gRPC methods accept the service credential and, on most services, a
user session, delegated API token or delegated wallet assertion as well. The
credential decides whose data a request may touch, not the request:

| Caller                                 | `tenant_id` in the request             | `tenant_id` left out                                                              |
| -------------------------------------- | -------------------------------------- | --------------------------------------------------------------------------------- |
| Service credential                     | Any tenant                             | Refused where the method needs a tenant; never means every tenant's customer data |
| Platform-operator session              | Any tenant                             | The operator's own tenant, or every tenant on methods that are operator-only      |
| Other sessions, API tokens and wallets | Its own; `PERMISSION_DENIED` otherwise | Its own tenant                                                                    |

`pkg/middleware` holds the rule. `RequestTenantInterceptor` refuses a foreign
`tenant_id` before the handler of every unary method in Commodore, Purser and
Periscope Query. Handlers take the tenant from `RequestTenant`, or from
`OwnTenant` where a platform operator has no exemption. A lookup by object ID or
hash calls `CustomerTenant` and puts the answer in its query, so another
tenant's object is not found. A platform-operator grant counts only on an
interactive session, never on a delegated token.

A gateway feature that must reach another tenant's object for the signed-in
caller, such as playing a public artifact by its hash or checking whether the
owner of a stream can be paid, sends the service credential.

Two kinds of request still answer a v0.3.24 gateway that sends the viewer's
token there, so that a mixed-version rollout refuses no viewer:

| Method                                                              | Answer about another tenant                                                                                               |
| ------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------- |
| Purser `GetTenantAdmissionStatus`                                   | Billing model, suspension, whether prepaid credit is used up, collection readiness, and the tier as `free` or `paid` only |
| Commodore `ResolveClipHash`, `ResolveDVRHash`, and `ResolveVodHash` | The owner's tenant ID and the public playback ID, both of which `ResolvePlaybackID` tells every caller                    |

Each such answer logs a warning and counts in `<service>_foreign_tenant_compat_reads_total`.
`api_billing/internal/grpc/foreign_admission.go` and
`api_control/internal/grpc/foreign_artifact_playback.go` hold them. They serve
only gateways up to v0.3.24: once no such gateway can run beside these services,
a user token gets `PERMISSION_DENIED` and not found there as well.

Purser's `GetClusterPricing` and `GetClustersPricingBatch` show every caller the
price of a cluster. The Stripe product, price and meter behind it are returned
to services, platform operators and the tenant that owns the cluster. Purser
leaves them out when Quartermaster cannot name the owner.

Commodore, Purser, Periscope Query and Foghorn each run
`pkg/testutil/methodaccess` over their real server and interceptors. It
enumerates the registered methods and calls each one as customer A for customer
B. A new method fails the test until it is proven by that call, by its own
two-customer test, or listed as service-only, operator-only or public with a
reason. `MaxListed` must equal the length of the list: lower it when a method
leaves the list, and prove a new method instead of raising it.

An ID that is no UUID gets the answer of an ID that names nothing, never a
database error. `TenantIDFormatInterceptor` refuses a malformed tenant ID with
`INVALID_ARGUMENT` before the handler. For any other ID the handler asks
`globalid.IsUUID` before the query and answers as for an unknown one; a list
refuses a malformed page cursor through `pagination.ParseUUID`.
`methodaccess.RunMalformedIDs` puts a malformed value in every string field of
every unary method of a service over a real PostgreSQL and fails when PostgreSQL
had to refuse it, so a new method or field needs no entry. It does not reach a
field that is read only after a row was found, unless the test seeds that row,
nor streaming methods and HTTP handlers.

## Operator suspension

An operator suspends a tenant in Commodore. Commodore revokes its sessions and
refresh tokens, refuses its API tokens, wallets and stream keys, publishes an
inactive media authority, and delivers the state to Quartermaster. Every other
service learns it from `ValidateTenant`, whose `operator_suspended` is separate
from the billing suspension `is_suspended`.

`pkg/tenantstate.Guard` is the shared check. It keeps an answer for 15 seconds
and a failed read for one second. A service that performs a privileged effect
checks at the point of the effect, also for service-token calls that name the
tenant, because Bridge is not the only caller.

| Service  | What a suspended tenant is refused                                                                      | When the state cannot be read                                                            |
| -------- | ------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------- |
| Bridge   | Every GraphQL operation and MCP session of the tenant itself, before any payment settles                | The last answer for up to 10 minutes, then ordinary requests pass to the owning service  |
| Purser   | Checkouts, top-ups, tier changes, x402 quotes and settlement, automatic top-ups                         | `UNAVAILABLE`; automatic top-ups wait                                                    |
| Bosun    | Every webhook write, test and replay; pending deliveries become `skipped`                               | Writes `UNAVAILABLE`; deliveries use the last answer for 10 minutes, then wait           |
| Skipper  | Chat over gRPC and HTTP, heartbeat and Lookout investigations                                           | Chat `UNAVAILABLE`; investigations use the last answer for 10 minutes, then skip a cycle |
| Foghorn  | Playback and ingest, from the signed authority or `ValidateTenant`; no viewer payment is settled for it | The signed authority until it expires; without one, viewer resolves answer `UNAVAILABLE` |
| Chandler | Its thumbnails and other assets, from Commodore's withheld list                                         | The last list; nothing is withheld before the first list arrives                         |

Purser still answers reads, records provider webhooks and crypto receipts, and
lets an existing invoice be paid. Periscope Query, Signalman and Lookout rely on
the session revocation projection and on Bridge.

A refusal the account's own caller sees is `PERMISSION_DENIED` with the
`ErrorInfo` reason `ACCOUNT_SUSPENDED` (`grpcutil.AccountSuspendedError`), which
`SanitizeError` preserves. Bridge returns it as `code: ACCOUNT_SUSPENDED`, with
HTTP 403 for an API token or wallet, and the sign-in and refresh routes return
`error_code: ACCOUNT_SUSPENDED` with 401. A deactivated user of an account that
is not suspended gets `ACCOUNT_INACTIVE` in the same places. Both carry the
notice of `pkg/refusal`. A session that was already open is
signed out like any revoked session. A viewer of someone else's content gets the
ordinary refusal, never the owner's account state. Unsuspending restores no
session, skipped delivery or cancelled top-up.

## Native credential ownership and compatibility

CLI storage uses `cli_session`, `cli_refresh` and `cli_bridge_url`; the tray
owns separate credentials. CLI renewal is serialized across processes and
stays bound to the original Bridge. `FW_USER_TOKEN` belongs to the invoking
process and is neither refreshed nor overwritten. CLI logout revokes the
stored CLI session, even when that invocation has a borrowed environment token.
Failures retain credentials for retry; `logout --local` explicitly clears only
local storage.

`auth status` authenticates with Bridge before displaying identity and session
expiry. `auth sessions list`, `revoke` and `revoke-others` use the shared GraphQL
operations and manage only the caller's sessions. Stored credentials use their
login Bridge; borrowed environment credentials use the active context without
reading storage or renewing. Requests refuse redirects. Own-session revocation
clears credentials under the renewal lock only if both the Bridge and stable
session ID still match, preserving a concurrent replacement login.

The tray binds its stored access and refresh credentials to its login Bridge.
Requests and child CLI handoffs cannot use them after a context switch to a
different Bridge. Credentials saved without an origin require a fresh sign-in.
Refreshes are coalesced, redirects are refused, outages retain credentials and
definitive rejection clears them locally. An automatic recovery failure never
calls server logout.

Manual browser and tray logout waits for successful server revocation before
discarding credentials. Expired access is renewed once; outages keep credentials
available for another attempt and display an error. Tray logout waits for an
in-flight refresh to finish so it cannot discard a committed rotation's result.
The tray freezes the destination Bridge for the logout request.

A valid legacy browser token without a session ID receives HTTP 409 with
`SESSION_REFRESH_REQUIRED` from logout, without cookie changes. The browser
renews the session and retries named logout. Automatic session-end handling
clears local state without sending another logout request.

CLI and tray retry the legacy cookie refresh path only for the older Bridge's
HTTP 400 `invalid request` PKCE validation response. Invalid grants, unsupported
grants, outages and redirects never select that path. Credentials without a
named session use local sign-out against old platforms, avoiding their global
logout semantics.

## Personal security activity

`securityActivityConnection` reads 90 days of sign-in, session-revocation,
password and wallet-link events through Periscope. Its RPC accepts pagination
only; tenant and user come from the interactive credential. API tokens, wallet
header delegations and service credentials cannot read this surface. Owner,
event-type and time predicates run before mirror deduplication in `api_events`.
The subject is the payload's `user_id`, independently of the audit actor, so
anonymous sign-in events and operator-initiated revocations remain attributed
to their affected user. The API exposes typed event metadata and omits raw
payloads, internal errors and token identifiers. Successful wallet sign-ins
record the verified wallet identity ID in the committed auth event. Auth events
store source IPs as IPv4 /24 or IPv6 /48 buckets, with invalid or absent addresses
left empty. Native sign-in events use the source metadata saved with the approved
grant rather than the later polling or code-redemption request.

## Security email

Interactive issuance records unfamiliar-device alerts in `account_email_outbox`
in the session transaction. Familiarity uses the original `(client_id,
device_label)` as a hashed key scoped to the tenant and user, retained for
90 days and touched by successful refreshes. Renaming the displayed session
label does not change that identity. Browser defaults describe browser and OS
without version numbers. Refresh-token theft queues a separate alert when the
affected session is revoked; `(kind, session ID)` deduplicates each obligation.
Neither alert has an opt-out.

Security rows use `security_pending`, which older verification-only workers
cannot claim or abandon. The upgraded worker leases both kinds with the same
fenced settlement and retry policy. Verification retains its 24-hour window;
security alerts retry through SMTP outages without that deadline. Missing SMTP
configuration leaves the alert pending. Delivery waits for a linked address to
be verified; wallet accounts without an address cannot receive email.

Alerts contain device, client, originating IP, UTC time and an Account → Security
link, with optional local MMDB location and provider attribution. They contain
no access or refresh credential. Missing GeoIP data does not block delivery.
History cleanup discovers at most 100 expired device keys and 100 terminal
email keys per sweep, then rechecks each owner's key. Familiarity expires after
2160 hours and terminal email metadata after 720 hours; pending alerts remain.

## Requests that do not reveal accounts

`Register`, `ForgotPassword`, `ResendVerification` and `LinkEmail` answer alike
whether or not an address has an account. What the address's owner needs to know
is mailed instead.

- `ForgotPassword` and `ResendVerification` do not look the address up. They
  write one `account_email_outbox` row (`password_reset`,
  `verification_resend`) keyed by a UUID derived from the normalized address,
  with the nil tenant. A second request within five minutes changes nothing. The
  worker finds the account, creates the token and sends the mail to the stored
  address; a row for an unknown address completes without mail. Settling a row
  removes the address from it.
- A password reset link is created at each send attempt and is valid for one
  hour from then. A reset that could not be delivered within an hour is dropped;
  the other requests are dropped after 24 hours.
- `Register` with an address that delivers to an existing user's mailbox creates
  nothing, returns the answer of a new account and queues an `address_in_use`
  notice to that user, at most once per hour. An owner who never verified also
  gets a new verification link. Input that would be refused later is refused
  before the lookup, and the answer is held for at least one second because
  creating a tenant takes longer than queueing a mail.

These rows use `security_pending` with a JSON payload, like the security alerts,
and share their lease and retry policy.

Signing in is not part of this: the correct password of an unverified account is
answered with `EMAIL_NOT_VERIFIED`, any other refusal as invalid credentials.

## Retention

Commodore runs bounded retention sweeps once per minute. Consumed or expired
authorization codes and expired device codes are removed after 24 hours.
Sessions are eligible 720 hours after revocation or idle expiry; the schema
keeps idle expiry at or before absolute expiry. Session refresh children are
locked and removed in batches of at most 100 per sweep before their parent is
deleted. A separate indexed pass removes at most 100 refresh rotations that
expired over 720 hours ago, including those belonging to still-live named
sessions. Every mutation includes the full tenant and user owner. Transactions
use the shared serialization/deadlock retry helper; rolled-back writes do not
consume the committed batch budget.

During mixed-version operation, a live refresh token without session ownership
preserves that owner's chain history. Cleanup checks for a live legacy successor
in a fresh READ COMMITTED statement after locking its candidate tokens. Locked
rows are skipped, and keyset cursors continue past protected owners before
wrapping to revisit them. This prevents cleanup from erasing the original-age
anchor of a chain being rotated by an older issuer. Revocation snapshots remain
available far longer than an access token can verify.

## Release state

The pending `v0.3.15` expand migration adds the session table, nullable refresh
ownership and authorization-code metadata. Existing-table indexes build online
and are validated after deployment. The service-owned
`commodore_auth_sessions_v0_3_15` data migration must finish before contract.
No session-ownership `NOT NULL` contract ships in the foundation migration.

Session management is self-service across the dashboard, CLI and GraphQL API.
The Security page, mandatory alerts, personal activity reader and native
approval details use the contracts described here. Team-member session
administration belongs to the separate team-role model.

## Dashboard controls

`/account/security` presents personal sessions, password controls, linked wallets
and 90-day security activity. Session, identity and activity reads have separate
loading/error state; an analytics failure does not hide session controls.
Session and wallet removals use confirmation dialogs. A failed mutation retains
its rows and credentials; only acknowledged current-session revocation clears
local state. The browser's existing logout path handles an explicitly selected
current session. An explicit `SESSION_REFRESH_REQUIRED` pre-execution refusal can
renew and retry once; other mutation errors are not automatically replayed.

Sign-in methods load from `GET /auth/me/wallets` through the existing interactive
JWT boundary, independently of cached profile snapshots. The owning service
filters by both user and tenant. Read failures remain errors instead of becoming
empty wallet lists. The server's owner lock and verified-password check still
protect final-wallet removal; the UI adds confirmation and the same conservative
availability hint. Settings links here instead of duplicating identity controls.

Device and PKCE consent show original request details, explicit expiry and the
warning to approve only a user-initiated sign-in. Device lookup responses are
bound to the submitted code so late responses cannot label a different code.
An invalid signed PKCE context never falls back to unverified URL metadata.
Legacy approval displays unknown provenance instead of inventing device details.
