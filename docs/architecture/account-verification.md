# Account verification

A tenant is either unverified or verified. A new tenant starts unverified, on Free and on a wallet
account's zero-balance pay as you go alike. A free tenant ingests, and its
owner previews its streams in the dashboard. Public playback, restreaming, pull sources, video
imports from a URL and the full free tier need a verified tenant. The trust level stops throwaway free accounts from relaying
pirated or abusive streams to an audience, without charging honest users.

## How a tenant becomes verified

| Path     | Where it is decided                                                                                                                                                                                                                                                                                                                                 |
| -------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Card     | `startCardVerification` opens a Stripe Checkout in setup mode (card only, nothing charged). The `checkout.session.completed` webhook with purpose `account_verification` reads the SetupIntent's card fingerprint, brand and last four, and `verification.Service.VerifyByCard` verifies the tenant unless a `FingerprintChecker` refuses the card. |
| Payment  | Database triggers in Purser verify the tenant in the transaction that records a settled payment: a balance top-up, a confirmed invoice payment or a paid Stripe invoice, each above zero.                                                                                                                                                           |
| Plan     | Triggers verify a tenant on a tier it committed to pay for, or with an operator grant (method `paid_tier`). See [Accepted evidence](#accepted-evidence).                                                                                                                                                                                            |
| Operator | `frameworks admin tenants verify <tenant-id> --reason` and `unverify` call Purser `AdminSetTenantVerification`. Unverifying sets `operator_hold`: no card or payment verifies the tenant again until an operator does.                                                                                                                              |

`VerifyByCard` takes a transaction advisory lock on the card fingerprint before any check, so two
tenants verifying the same card at the same moment are serialized: the second reads the first's
committed claim. `DuplicateCardChecker` refuses a card whose fingerprint already verifies another
tenant, unless that tenant is active and has evidence of its own, and the customer sees "This card
already verifies another free account. Upgrade this account or contact support." The message never names the other account. Fingerprints stay recorded after suspension,
closure and an operator unverify. `BlocklistChecker` asks Commodore's platform blocklist
(`IsBlocked`, type `card_fingerprint`) about every card; a blocked card is refused with the same
`card_unavailable` refusal the customer sees for any unusable card, and only the operator audit
records `blocked_card`. Without a blocklist answer the attempt fails and the webhook is retried.
Further checks implement `FingerprintChecker` and are passed to `verification.New`. A wallet account
without an email verifies by card too; its Stripe customer is named after the tenant.

Every change and refused attempt is appended to `purser.tenant_verification_events` with its actor
and reason, and enqueues a media authority refresh so the media plane picks up the new level. A
subscription change or operator grant that verifies a tenant queues no separate verification refresh:
the `subscription_authority_changed` refresh its own change queues invalidates the same caches and
recompiles the same tenant authority. The
trust level is part of the tenant authority's dependents digest, so Commodore also recompiles every
media object of the tenant. A live stream's sealed secret carries its push targets and pull source
only while the tenant is verified, so verifying changes the secret and publishes a new object
version; the cell's apply of it re-arms the live publisher's restreams, and the next viewer resolves
the pull source, without a republish. Delivering that refresh also asks Commodore to invalidate the
tenant's cached decisions, which Commodore fans out to every Foghorn, so a newly verified tenant is
not refused from a cached unverified answer. The refresh is retried until both the authority refresh
and the invalidation succeed.

A tenant's row in `purser.tenant_verifications` decides its trust level, an operator unverify
included. A tenant without a row reads the level its evidence gives it. Purser's admission and
billing status, `GetTenantVerification`, the reminder
sweep, and the row lock that card and operator changes take all use it. The lock writes a missing
row with that level, so a refused card cannot turn a paying tenant unverified.

## Accepted evidence

`purser.tenant_verification_evidence` is the one definition: somebody paid, committed to pay, or an
operator arranged the account. The name of the tier is not evidence. A wallet account holds
zero-priced pay as you go from sign-up, so that tier alone verifies nobody.

| Evidence                                                                                                       | Answer      |
| -------------------------------------------------------------------------------------------------------------- | ----------- |
| A subscription, not cancelled, on a tier with a base price or an enterprise contract                           | `paid_tier` |
| An operator grant on a tier other than Free, in force or ended (sponsored, waived and trial arrangements)      | `paid_tier` |
| A settled balance top-up above zero: card, crypto deposit or x402                                              | `payment`   |
| A confirmed invoice payment above zero, including one an operator recorded                                     | `payment`   |
| A paid Stripe invoice above zero, which is how a monthly cluster subscription billed by Stripe is paid         | `payment`   |
| Zero-priced pay as you go or Free, operator or promotional credit, a zero amount, or a pending checkout        | none        |
| A subscription with `trial_ends_at` and no payment method                                                      | none        |
| A payment that was fully returned: refund, chargeback, reorged deposit, failed x402 or credited Stripe invoice | none        |

A tier with a price is evidence because only a provider activation, an upgrade with a payment method
on file, or an operator puts a tenant on one. `CreateSubscription` assigns any tier without a
payment, so only services and platform operators may call it. A pending checkout stages the new tier
without assigning it. A cluster's price is not evidence, because the cluster's owner sets it; the
paid Stripe invoice is. `admin billing set-tier` to pay as you go without a grant is not evidence
either; verify such a tenant with `frameworks admin tenants verify`.

No amount threshold applies: any settled payment above zero verifies.

Evidence verifies and never unverifies. A tenant whose payment is later returned, or whose grant or
plan ends, keeps its recorded level until an operator changes it. An operator hold wins over all
evidence.

### Verifications without evidence

`frameworks admin tenants verification-review` (Purser `AdminListTenantVerificationsWithoutEvidence`)
counts and lists the tenants recorded as verified by `paid_tier` that have no accepted evidence,
whatever plan they hold now: moving to Free keeps the recorded level, so such a tenant is listed too. It
only reads, and these tenants stay verified. An operator confirms one with `admin tenants verify`,
which records the decision and takes it off the list, or withdraws it with `admin tenants unverify`.

## Where it is enforced

Purser owns the trust level. It reaches the media plane through the existing admission data:
Purser admission and billing status carry `account_unverified`, Quartermaster `ValidateTenant`
passes it on, Commodore's stream key validation, stream context and the signed media authority
(`TenantAuthority.account_unverified`) carry it, and Foghorn reads it from local authority or the
connected billing cache.

Foghorn keeps the trust level in three places. A ready local tenant authority is stored in Foghorn's
database and answers until its validity ends. The connected billing cache holds Purser's answer in
memory for 10 minutes, served stale for 5 more while a refresh fails. `foghorn.tenant_trust_levels`
keeps the last level any billing read returned for each tenant and survives restarts. When billing
cannot be read, viewer admission holds the tenant to that remembered level, and a tenant whose level
was never observed to owner preview only. A verified tenant that was seen once therefore keeps public
playback through a Purser outage and a Foghorn restart, as far as the other billing checks admit it.
The abuse evaluator reports a tenant whose billing cannot be read as unknown, never as unverified.
When Commodore cannot read Purser for a running stream's restream targets or pull source, the trust
level of the tenant's current signed media authority decides, and a tenant without one is treated
as unverified.

| Surface          | Unverified tenant                                                                                                                                                                                                                                                                                                                 |
| ---------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Ingest           | Admitted, unless its prepaid balance is empty, as for a wallet account that never paid.                                                                                                                                                                                                                                           |
| Playback         | Only with an owner preview token. Foghorn refuses others with `STREAM_NOT_PUBLIC`, reason `tenant_unverified`, on gRPC and HTTP resolve, `PLAY_REWRITE` and `USER_NEW`. The playback grant blocks new edge-local sessions, and Purser caps the tenant's concurrent viewers at 3 so a leaked preview URL cannot serve an audience. |
| Restream targets | Commodore refuses creating or enabling them, or changing their address, with `ACCOUNT_VERIFICATION_REQUIRED`. The signed live-stream secret carries no push target. Stream key validation, authority reconciliation and local ingest leave the target set empty.                                                                  |
| Pull sources     | Commodore refuses creating or enabling them, or changing their address, and the signed live-stream secret carries the source as disabled without its address. Stream context admission and Foghorn's source decision refuse resolving them.                                                                                       |
| Video imports    | Commodore refuses importing from a URL with `ACCOUNT_VERIFICATION_REQUIRED`. Uploads stay open. An import accepted earlier keeps running.                                                                                                                                                                                         |
| Webhooks         | Open: playback-auth and event webhooks may be set up before verification.                                                                                                                                                                                                                                                         |
| Abuse rules      | Foghorn's abuse evaluator reads the trust level through the trigger processor; an unverified tenant with an audience matches `young_account_audience`.                                                                                                                                                                            |

### Owner preview tokens

Commodore's `ResolveViewerEndpoint` mints an owner preview token when the caller is a signed-in user
of the stream's tenant: `v1.<claims {tid, kid, exp}>.<signature>`, signed with Commodore's media
authority key over a domain-separated message (`frameworks-owner-preview-v1\x00`) and valid for 15
minutes. Foghorn verifies it with `MEDIA_AUTHORITY_TRUST_SET`, refuses tokens valid for more than an
hour, and stamps it on resolved URLs as the `fwpreview` query parameter so `PLAY_REWRITE` and
`USER_NEW` admit the same session. Without a trust set no preview token verifies, and every viewer
of an unverified tenant is refused.

## Customer surfaces

- API, GraphQL and MCP refusals: code `ACCOUNT_VERIFICATION_REQUIRED`, message "Verify your account
  (add a card with no charge, or top up) to restream to other platforms.", "... to use a pull
  source." or "... to import videos from a URL.", and `verify_url`
  (`grpcutil.AccountVerificationRequiredError`, mapped by the gateway's `PublicGRPCError`).
- Web app: a banner on the dashboard and stream pages that cannot be dismissed, `/account/verify`
  with the card and top-up options, a preview badge on the stream page, and the share, embed,
  playback URL and restream sections replaced by a verify notice.
- Player: "This stream isn't public yet" for `STREAM_NOT_PUBLIC`.
- Email: the sign-up email explains preview and verification; Purser sends one reminder a day after
  sign-up to an unverified tenant that has ingested (`reminder_sent_at`).

## Rollout

Every wire carries the negative-sense field `account_unverified`, so a producer that predates
v0.3.19 leaves it unset and its tenants read as verified: Purser admission and billing status,
Quartermaster `ValidateTenant`, and Commodore's stream key validation, stream context and media
authority. A Foghorn that predates v0.3.19 does not read the field and holds no tenant to owner
preview. Media authorities signed before Commodore runs v0.3.19 carry no trust level until they are
recompiled; the classification data migration enqueues a refresh for every unverified tenant.

This fail-open window opens when the first v0.3.19 service starts and ends when Purser,
Quartermaster, Commodore and every Foghorn run v0.3.19 and the classification's refreshes are
delivered. From the moment Commodore runs v0.3.19, the live-stream secrets it signs for an unverified
tenant carry no push target or pull source, so a Foghorn that predates v0.3.19 cannot restream or
pull for that tenant; it can still admit its public playback until it is upgraded.

The classification runs in the postdeploy phase, after the new Purser serves. Until it has written a
tenant's row, Purser answers that tenant from `purser.tenant_verification_evidence`, the predicate
the classification verifies by, so a paying tenant reads verified from the moment Purser v0.3.19
starts, and keeps its public playback, restreams and pull sources whether or not the classification
has run, finished, or failed. Foghorn's trust memory and Commodore's signed authorities never see an
unverified answer for it. Only a tenant without evidence reads unverified without a row, which is the
level the classification gives it. The classification writes the row of every tenant with evidence
and enqueues the authority refresh of every unverified tenant; its `verify` step rejects a
tenant with evidence whose row is neither verified nor held by an operator.

## Limits

- A cell without a seal key for live-stream secrets keeps a live publisher's restream set when the
  tenant becomes verified; the restreams start on its next publish.
