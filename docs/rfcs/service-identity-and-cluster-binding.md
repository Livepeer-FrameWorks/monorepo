# RFC: Service Identity and Cluster Binding

## Status

Draft (partly implemented). Foghorn federation's PeerChannel binds the claimed
`cluster_id` to the caller's internal-CA node identity (URI SAN plus
Quartermaster service-cluster assignments); see `docs/architecture/tls.md` and
`docs/architecture/federation.md`. Every other S2S call still uses the static
`SERVICE_TOKEN`, with `cluster_id` as attribution; service JWTs are not built.
Bootstrap tokens cover service/node provisioning and enrollment tokens edge auth
(`docs/architecture/edge-auth.md`).

## TL;DR

- Current service-to-service auth uses a shared static `SERVICE_TOKEN`.
- The current federation trust boundary contains only provider-operated physical Foghorns;
  self-hosted Helmsmans do not receive the token or participate in Foghorn federation.
- Desired-state/bootstrap flows now create service and node inventory through
  Quartermaster, but those records are not yet used as signed runtime service identity.
- Introduce a service JWT (or similar) to make `cluster_id` non-forgeable.
- Quartermaster issues and validates service identity for registration.

## Owning services / modules

Quartermaster (`api_tenants`) owns bootstrap/enrollment token issuance and revocation (`internal/bootstrap`, gRPC handlers in `internal/grpc/server.go`); `pkg/middleware` and `pkg/clients/*` carry the shared service-auth interceptor and client wiring; `pkg/auth` holds the token helpers.

## Current State

- gRPC middleware accepts either a shared `SERVICE_TOKEN` or a user JWT.
- Shared gRPC clients forward a user JWT when present and fall back to the service token.
- Provider-operated Foghorns use the shared token as their first-party federation trust boundary;
  request cluster IDs are routing attribution within that boundary.
- Service/node bootstrap tokens carry tenant/cluster/node constraints during provisioning,
  but runtime S2S calls still use the static service token model.

Evidence:

- `pkg/middleware/grpc.go`
- `pkg/clients/*/grpc_client.go`
- `api_tenants/internal/bootstrap`
- `api_tenants/internal/grpc/server.go` (`CreateBootstrapToken` :8283, `CreateEnrollmentToken` :2008, `RevokeBootstrapToken` :8475)
- `pkg/auth`

## Problem / Motivation

A shared static token cannot carry trustworthy identity or cluster claims. Admitting third-party or
sovereign Foghorns therefore requires verifiable service identity and cluster binding to prevent
accidental or malicious impersonation. This does not block federation among provider-operated
Foghorns that are already inside the shared-token trust boundary.

## Goals

- Verifiable service identity for internal calls.
- Non-forgeable `cluster_id` attribution.
- Safe rotation without coordinated downtime.

## Non-Goals

- Replacing user JWTs.
- Full OIDC or SPIFFE integration in this RFC.
- Replacing the trusted first-party Foghorn federation boundary before third-party Foghorns are
  admitted.

## Proposal

- Introduce a service token class (JWT or similar) with claims:
  - `sub` (service type)
  - `cluster_id`
  - `aud` (internal)
  - `iat`/`exp`
- Use asymmetric signing with a rotating key set.
- Quartermaster becomes the issuer and validates registration against desired state.

## Impact / Dependencies

- Middleware in `pkg/middleware` and `pkg/auth`.
- Quartermaster gRPC APIs and schema for service inventory.
- Service client auth in `pkg/clients/*`.

## Alternatives Considered

- Continue shared static token (status quo).
- mTLS with SPIFFE/SPIRE (stronger, higher complexity).

## Risks & Mitigations

- Risk: issuer outage blocks new tokens. Mitigation: cached tokens + TTL.
- Risk: rotation errors. Mitigation: `kid` + multi-key verification.

## Migration / Rollout

1. Add service-JWT support alongside static token.
2. Quartermaster issues service JWTs.
3. Require service JWT for registration.
4. Deprecate static token for S2S.

## Open Questions

- ~~Should issuance be centralized in Quartermaster or separate auth service?~~ Quartermaster issues service JWTs. Vault stores the signing key set (see `RFC_vault_secrets_management.md`). No separate auth service needed.
- Long-term: migrate to mTLS/SPIFFE?

## Relationship to Vault RFC

Vault and service identity are complementary. Vault replaces `SERVICE_TOKEN` as a stored secret (runtime secret management). This RFC replaces `SERVICE_TOKEN` as an auth mechanism (verifiable identity with cluster claims). With both implemented, Quartermaster issues service JWTs signed with keys from Vault, and `SERVICE_TOKEN` is fully retired.

## References, Sources & Evidence

- `pkg/middleware`
- `pkg/auth`
- `api_tenants/`
- `pkg/proto`
- `docs/rfcs/RFC_vault_secrets_management.md`
