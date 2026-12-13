# Account verification

A tenant is either unverified or verified. A new free tenant starts unverified: it ingests, and its
owner previews its streams in the dashboard. Public playback, restreaming, pull sources and the full
free tier need a verified tenant. The trust level stops throwaway free accounts from relaying
pirated or abusive streams to an audience, without charging honest users.

## How a tenant becomes verified

| Path     | Where it is decided                                                                                                                                                                                                                                                                                                                                 |
| -------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Card     | `startCardVerification` opens a Stripe Checkout in setup mode (card only, nothing charged). The `checkout.session.completed` webhook with purpose `account_verification` reads the SetupIntent's card fingerprint, brand and last four, and `verification.Service.VerifyByCard` verifies the tenant unless a `FingerprintChecker` refuses the card. |
| Payment  | Database triggers in Purser verify the tenant on a settled top-up, a confirmed invoice payment, or a paid tier (`purser.verify_tenant_from_payment`).                                                                                                                                                                                               |
| Operator | `frameworks admin tenants verify <tenant-id> --reason` and `unverify` call Purser `AdminSetTenantVerification`. Unverifying sets `operator_hold`: no card or payment verifies the tenant again until an operator does.                                                                                                                              |

`DuplicateCardChecker` refuses a card whose fingerprint already verifies another tenant, and the
customer sees "This card already verifies another free account. Upgrade this account or contact
support." The message never names the other account. Fingerprints stay recorded after suspension,
closure and an operator unverify. `BlocklistChecker` asks Commodore's platform blocklist
(`IsBlocked`, type `card_fingerprint`) about every card; a blocked card is refused with the same
`card_unavailable` refusal the customer sees for any unusable card, and only the operator audit
records `blocked_card`. Without a blocklist answer the attempt fails and the webhook is retried.
Further checks implement `FingerprintChecker` and are passed to `verification.New`.

Every change and refused attempt is appended to `purser.tenant_verification_events` with its actor
and reason, and enqueues a media authority refresh so the media plane picks up the new level.

At the v0.3.19 upgrade, the data migration `purser_tenant_verification_classification_v0_3_19`
verifies every tenant with a settled payment or a paid tier and leaves every other free tenant
unverified.

## Where it is enforced

Purser owns the trust level. It reaches the media plane through the existing admission data:
Purser admission and billing status carry `account_unverified`, Quartermaster `ValidateTenant`
passes it on, Commodore's stream key validation, stream context and the signed media authority
(`TenantAuthority.account_unverified`) carry it, and Foghorn reads it from local authority or the
connected billing cache. Every wire carries the negative-sense field, so a producer that predates it
reads as verified.

| Surface          | Unverified tenant                                                                                                                                                                                                                                                                                                                 |
| ---------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Ingest           | Admitted.                                                                                                                                                                                                                                                                                                                         |
| Playback         | Only with an owner preview token. Foghorn refuses others with `STREAM_NOT_PUBLIC`, reason `tenant_unverified`, on gRPC and HTTP resolve, `PLAY_REWRITE` and `USER_NEW`. The playback grant blocks new edge-local sessions, and Purser caps the tenant's concurrent viewers at 3 so a leaked preview URL cannot serve an audience. |
| Restream targets | Commodore refuses creating or enabling them with `ACCOUNT_VERIFICATION_REQUIRED`. Stream key validation, authority reconciliation and local ingest leave the target set empty.                                                                                                                                                    |
| Pull sources     | Commodore refuses creating or enabling them; stream context admission and Foghorn's source decision refuse resolving them.                                                                                                                                                                                                        |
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
  (add a card with no charge, or top up) to enable public playback.", and `verify_url`
  (`grpcutil.AccountVerificationRequiredError`, mapped by the gateway's `PublicGRPCError`).
- Web app: a banner on the dashboard and stream pages that cannot be dismissed, `/account/verify`
  with the card and top-up options, a preview badge on the stream page, and the share, embed,
  playback URL and restream sections replaced by a verify notice.
- Player: "This stream isn't public yet" for `STREAM_NOT_PUBLIC`.
- Email: the sign-up email explains preview and verification; Purser sends one reminder a day after
  sign-up to an unverified tenant that has ingested (`reminder_sent_at`).

## Limits

- Two tenants verifying with the same card at the same moment can both pass the duplicate check; the
  audit records both fingerprints for review.
- With Purser unreachable, connected Foghorn uses its cached billing status. With no cached status
  and no local authority it cannot tell the trust level and admits playback, as its other billing
  checks do; the abuse evaluator reports such a tenant as unknown, never as unverified.
- A tenant that becomes verified gets its restream targets back on its next publish or authority
  reconciliation, not mid-session.
- Media object authority secrets still list push targets; Foghorn filters them for unverified
  tenants.
