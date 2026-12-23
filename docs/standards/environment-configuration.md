# Environment Configuration

## Current Shape

As of the April 2026 audit, a lightweight scan finds about 290 unique environment variables read in code and about 287 declared across `.env`, `config/env/*.env`, and frontend example files. Treat those numbers as drift indicators, not a contract: configgen output, shell scripts, compose interpolation, and generated examples can move the count without changing the supported operator surface.

That surface is not all "real" configuration. A large part of it is derived or duplicated:

- `config/env/base.env` is the canonical non-secret topology and public URL input.
- `config/env/secrets.env` is the canonical secret and operator-supplied input.
- `pkg/configgen/configgen.go` derives `.env` values such as `DATABASE_URL`, `KAFKA_BROKERS`, `*_URL`, `*_GRPC_ADDR`, and `VITE_*`.
- `docker-compose.yml` then remaps parts of that generated `.env` into per-container generic names such as `PORT`, `GRPC_PORT`, `KAFKA_CLIENT_ID`, and `KAFKA_GROUP_ID`.

The first rule should be: treat `.env` as generated output, not as a hand-maintained source of truth.

## Typed Service Configuration

Every Go service uses a typed configuration struct in `api_*/internal/appconfig`. The struct is the source of truth for what the service reads at startup:

- Every field carries `env`, `desc`, and `introduced` tags, plus `default`, `required`, `secret`, `deprecated`, and `replacement` where they apply. Shared keys come from the blocks in `pkg/config/blocks.go`. A port default of `@servicedefs.http_port` or `@servicedefs.grpc_port` resolves from `pkg/servicedefs`, so a port number is declared once.
- `config.Load` reports every missing or unparseable key in one startup error, without echoing rejected values. A value that is empty or only whitespace counts as unset.
- `introduced` is `v0.3.0` for a variable that existed at the schema migration floor. A new variable uses the next release version declared in `cli/internal/releases/catalog.yaml`, and the generator rejects any version outside the catalog. To rename a variable, keep the old field with `deprecated` and `replacement` until the release that removes it.
- A field that must follow a SIGHUP env-file reload is read through `config.Live` at use time. Every other field applies at startup.
- Steward and Skipper read email branding from the live snapshot when sending. Deckhand is startup-only and requires a restart; it does not advertise SIGHUP reload support.
- `/debug/config` records each loaded snapshot's source when it is decoded, so later environment changes cannot relabel a still-active startup value. Secrets remain redacted.
- CLI rendering checks required values, scalar syntax, and shared log-level/metadata-policy enums. Service-specific cross-field validation still runs in the service. `warning` is a supported log-level alias and metadata policy is case-insensitive; Helmsman tolerates unknown log levels on customer-managed edges.
- `make generate-config-reference` regenerates the operator page `website_docs/src/content/docs/operators/configuration-reference.mdx` and the CLI schema `cli/internal/configschema/config-schema.json`. `make verify-config-annotations` fails when either is stale, when an annotation is invalid, when a migrated command reads the environment outside its struct, or when a non-test file under `pkg/` reads the environment directly.
- Shared packages take their settings as parameters, filled from the service's typed configuration. The shared blocks `config.Logging`, `config.GRPCMetadataPolicy`, `config.SystemTenant`, and `config.GeoIP` carry `LOG_LEVEL`, `GRPC_METADATA_POLICY`, `SYSTEM_TENANT_ID`, and `GEOIP_MMDB_PATH`, and a block's `Validate` runs at load. Only these shared-package reads remain, listed in `sharedEnvReadAllowlist` in `scripts/configref/main.go`: the `BUILD_ENV` guard in `pkg/grpcutil/tls.go` and `pkg/clients/foghorn/grpc_client.go`, which fails closed because an injected flag would default to permissive; the `LOG_LEVEL` bootstrap read in `pkg/logging`, so logging works before configuration loads; the helpers in `pkg/config/env.go` and the env-file reload in `pkg/config/reload.go`; and test harness overrides in `pkg/testutil`.
- Migrated services serve `/ready` from dependency checks and the authenticated `/debug/config` and `/debug/pprof` endpoints through `pkg/server.NewServiceRouter`, and stop HTTP and gRPC listeners together through `pkg/server.Run`.
- Because the typed configuration is the complete set of keys a service reads, CLI provisioning writes only those keys to the service's env file on the host (native `/etc/frameworks/<service>.env`, the Compose `.env`, and Privateer's env): every variable of every command of the service in the schema, plus `BUILD_ENV`, `LOG_LEVEL`, `GIN_MODE`, `CLUSTER_ID` and `NODE_ID`. Services without a typed schema use an explicit allow-list in `cli/pkg/provisioner/service_env.go`: the Livepeer gateway and signer get `LP_*`, `FRAMEWORKS_*` and `LIVE_AI_*` plus the process keys go-livepeer reads (the gateway also `SERVICE_TOKEN` for Decklog); Metabase `MB_*`/`JAVA_*`; Grafana `GF_*`; Chartroom, Foredeck and Logbook their listener, proxy-header, `PUBLIC_*` and basemap keys. The task env still starts from the whole shared and cluster env so the renderer can derive values such as `DATABASE_URL` from `DATABASE_PASSWORD`, but platform credentials such as `CLOUDFLARE_API_TOKEN` or LLM keys never reach a process that does not read them. `SERVICE_TOKEN_ACCEPTED` goes to service-token receivers through their typed configuration. A new key a service reads must be added to its typed struct (or, for the listed non-Go services, to their allow-list), or provisioning will not deliver it.

## Canonical Layers

Use these layers when adding or reviewing config:

| Layer                          | Purpose                                            | Examples                                                                          |
| ------------------------------ | -------------------------------------------------- | --------------------------------------------------------------------------------- |
| Canonical base input           | Shared topology, public URLs, non-secret defaults  | `POSTGRES_HOST`, `QUARTERMASTER_HOST`, `GATEWAY_PUBLIC_URL`, `STREAMING_EDGE_URL` |
| Canonical secret input         | Credentials, API keys, operator-only values        | `JWT_SECRET`, `SERVICE_TOKEN`, `STRIPE_SECRET_KEY`, `CLOUDFLARE_API_TOKEN`        |
| Derived output                 | Computed from canonical input                      | `DATABASE_URL`, `KAFKA_BROKERS`, `COMMODORE_GRPC_ADDR`, `VITE_GRAPHQL_HTTP_URL`   |
| Service-local runtime override | Only when one service genuinely needs its own knob | `DECKLOG_METRICS_PORT`, `SKIPPER_SOCIAL_INTERVAL`                                 |

If a variable can be derived deterministically, prefer deriving it over documenting another editable key.

## Main Duplication Buckets

### Internal service discovery

The repo carries the same service identity in several shapes:

- host vars such as `COMMODORE_HOST`
- port vars such as `COMMODORE_PORT` and `COMMODORE_GRPC_PORT`
- derived URLs such as `COMMODORE_URL`
- derived addresses such as `COMMODORE_GRPC_ADDR`

This is mostly fine if only host and port are editable. It becomes noisy when derived forms appear alongside their sources in generated env or docs.

Recommendation:

- Keep `*_HOST` and `*_PORT` or `*_GRPC_PORT` as canonical inputs.
- Derive `*_URL` and `*_GRPC_ADDR` only.
- Avoid adding new handwritten `*_URL` or `*_GRPC_ADDR` entries outside config generation.
- Keep service-to-service dependency facts in `pkg/topology/dependencies.go`;
  provisioning, mesh DNS, and runtime reconciliation should consume that
  catalog instead of adding service-specific discovery knobs.

### Runtime mode flags

- `BUILD_ENV`
- `NODE_ENV`
- `GIN_MODE`

Recommendation:

- Use `BUILD_ENV` as the shared app/runtime environment flag.
- Keep `NODE_ENV` only where frontend tooling expects it.
- Use `GIN_MODE` only for Gin behavior, not as the repo-wide environment selector.

### gRPC TLS and insecure toggles

There is a strong shared set already:

- `GRPC_ALLOW_INSECURE`
- `GRPC_METADATA_POLICY` (`allow`, `audit`, or `deny`; Foghorn deploys with `deny`)
- `GRPC_TLS_CA_PATH`
- `GRPC_TLS_CERT_PATH`
- `GRPC_TLS_KEY_PATH`

Recommendation:

- Prefer shared `GRPC_*` keys for TLS material and insecure dev/test policy.
- Use service-specific TLS authority names, for example
  `QUARTERMASTER_GRPC_TLS_SERVER_NAME`, when a process dials more than one gRPC
  service. A single process-wide ServerName is not valid for multi-client
  services.

### Cluster-access signing secrets

- `CLUSTER_ACCESS_MATERIALIZATION_SECRET` is rendered only to Quartermaster and
  Purser. It authenticates the narrow commercial/owner grant materialization
  and revocation envelopes; it is not a general service credential. Both
  services refuse to start without it and read it once at startup, so rotating
  it means updating both and restarting Purser and Quartermaster; until both
  restart, materializations and revocations fail. Local Compose supplies an explicit
  development-only fallback; non-development manifests must inject a shared,
  generated value.
- `FOGHORN_BALANCER_CAPABILITY_SECRET` is rendered to every Foghorn replica. It signs
  short-lived, node/cluster-bound public source-lookup URLs used by Mist. The
  capability is carried in the URL path because Mist replaces configured query
  parameters; rotation updates only managed stream sources, not the full edge
  configuration seed. Every HA replica must share the same secret or requests
  minted by one replica will fail when load-balanced to another.
- Local Compose supplies explicit development-only fallbacks for both secrets.
  Provisioning generates them when absent in development, while
  non-development manifests require shared secret inputs. Do not copy either
  key into tenant-hosted edge environments.

### Network observer secret

- `NETWORK_OBSERVER_SECRET` is the bearer secret of the network observer's prober and inventory
  API. Provisioning renders it only to `network-observer` and Bridge (and a manifest-declared
  `network-prober`); external probers hold the same value. `generate-shared` includes it, and
  `frameworks cluster secrets generate-network-observer --out <new-file>` emits only this key for a
  deployment that already has its platform secrets. Development provisioning generates it.
  Non-development provisioning requires it only when the manifest declares `network-observer`, and
  refuses to render the observer or Bridge with an absent or placeholder value.

### Media-authority signing keys

- `MEDIA_AUTHORITY_SIGNING_KEY_ID` and
  `MEDIA_AUTHORITY_SIGNING_PRIVATE_KEY_PEM_B64` are rendered only to Commodore. The private value
  is one base64-wrapped PKCS#8 Ed25519 PEM; there is no service-token or HMAC fallback.
- `MEDIA_AUTHORITY_TRUST_SET` is rendered only to Foghorn and is a JSON object mapping accepted key
  IDs to base64 raw Ed25519 public keys. An overlap set may contain current and next public keys;
  it never contains the private signer.
- Development provisioning generates one matching signer/trust tuple. Non-development
  provisioning requires a complete matching tuple and rejects partial or mismatched values.
  Local Compose has a fixed development-only tuple so restarting the stack preserves signatures.
  For a fresh deployment, operators generate the complete production shared-secret set with
  `frameworks cluster secrets generate-shared --out <new-file>`. For a v0.3.0 upgrade of an
  existing deployment, `frameworks cluster secrets generate-media-authority --out <new-file>`
  emits only `MEDIA_AUTHORITY_SIGNING_KEY_ID`,
  `MEDIA_AUTHORITY_SIGNING_PRIVATE_KEY_PEM_B64`, `MEDIA_AUTHORITY_TRUST_SET`,
  `MEDIA_AUTHORITY_SEAL_ROOT_SECRET`, and `FOGHORN_STATE_ENCRYPTION_KEY`, so unrelated existing
  credentials are not rotated. Import the chosen fragment into the SOPS-managed shared secret
  source. Lifecycle commands validate but never silently create or persist production keys.
- `MEDIA_AUTHORITY_SEAL_ROOT_SECRET` is a 32-byte hex deployment credential. The CLI uses HKDF to
  derive a distinct X25519 recipient for every declared control cell. The root is never rendered
  into a workload: Commodore receives only `MEDIA_AUTHORITY_SEAL_RECIPIENTS`, while each Foghorn
  receives only its cell's `MEDIA_AUTHORITY_SEAL_KEY_ID` and
  `MEDIA_AUTHORITY_SEAL_PRIVATE_KEY_PEM_B64`. This keeps pull URIs, native sources, webhook
  secrets, and multistream destinations out of the generally readable signed envelope and prevents
  one cell from decrypting another cell's section. The key ID is the truncated SHA-256 binding of
  control-cell ID and raw X25519 public key; both producer and consumer recompute it at startup.
  Treat these variables as renderer output rather than independently editable values.
- Rotating the seal root changes every derived recipient. v0.3.0 supports one active recipient per
  cell, so rotation is a coordinated maintenance operation: stop authority compilation, replace
  the rendered keys, reissue every secret-bearing authority, and verify cell convergence before
  relying on outage mode. Do not rotate while bundles encrypted only to the old key must remain
  usable through an outage.

### Restream destination and encryption-migration controls

- `RESTREAM_ALLOW_PRIVATE_DESTINATIONS`, `RESTREAM_ALLOWED_PRIVATE_CIDRS`, and
  `RESTREAM_DENIED_CIDRS` define the restream destination policy, which Commodore
  applies when a target is saved and Helmsman when a push starts; set them the same on both. Denials
  win over allowances, and metadata, loopback, link-local, unspecified, and
  multicast destinations remain blocked. These are non-secret deployment
  settings and belong in `base.env`.
- `FIELD_ENCRYPTION_KEY_ID` is the non-secret label embedded in new ciphertext
  envelopes. The key itself and all prior/legacy key material remain in the
  secret layer.
- `FIELD_ENCRYPTION_REQUEUE_QUARANTINE` is a new operator token for each repair
  retry. Set it before `FIELD_ENCRYPTION_ALLOW_QUARANTINE`; a migration already
  completed under the break-glass allowance does not reopen merely because a
  requeue token appears later.
- `FIELD_ENCRYPTION_ALLOW_QUARANTINE` acknowledges reviewed data loss, while
  `FIELD_ENCRYPTION_ACK_UNVERIFIED_LEGACY_KEY` must equal
  `I_ACCEPT_UNVERIFIED_LEGACY_KEY` only when every sampled legacy row is known
  to be corrupt. Neither setting supplies decryption material.

### Frontend/public URL mirrors

Chartroom, Foredeck and Logbook images are built once and run on any cluster, so no address may be compiled into them. When their container starts, `scripts/render-public-runtime-config.mjs` reads the canonical public URLs, `FROM_EMAIL`, `ABUSE_EMAIL`, the Turnstile site keys and the basemap keys from the environment. It writes them to `runtime-config.js` and over the placeholders in Foredeck's and Logbook's prerendered HTML, sitemaps and full-text export, and points the agent discovery files at the same hosts. A missing or malformed value stops the container. Application code reads them only through `website_application/src/lib/public-config.ts`, `website_marketing/src/config.js` and `website_docs/src/lib/public-config.ts`; each app's `build` fails when the output names a deployment's host. Adding a value means changing `packages/site-config/public-config.ts`, the renderer, the CLI's `cli/cmd/cluster_webapp_env.go` and its allow-list in `cli/pkg/provisioner/service_env.go`, and `docker-compose.yml`.

Go services take the addresses they hand to users, agents and chat channels from the same variables. `servicePublicURLs` in `cli/cmd/cluster_webapp_env.go` lists which ones the CLI derives for each service. A service leaves out a link, or does not serve a file, when one of these addresses is not set.

Documentation pages write addresses as `%TOKEN%`s (`website_docs/src/lib/tokens.ts`). The container cannot change Logbook's compressed, content-hashed search index, so the build makes it from pages rendered for `example.com`.

The dev servers (`vite dev`, `react-router dev`, `astro dev`) read `VITE_*` instead. The builds of Chartroom and Logbook read one each, `VITE_APP_URL` and `VITE_DOCS_SITE_URL`, for their base path. configgen derives all `VITE_*` from the canonical public URLs:

- `GATEWAY_PUBLIC_URL` -> `VITE_GATEWAY_URL`, `VITE_GRAPHQL_HTTP_URL`, `VITE_GRAPHQL_WS_URL`, `VITE_MCP_URL`, `VITE_WEBHOOKS_URL`, `VITE_AUTH_URL`
- `WEBAPP_PUBLIC_URL` -> `VITE_APP_URL`
- `MARKETING_PUBLIC_URL` -> `VITE_MARKETING_SITE_URL`
- `DOCS_PUBLIC_URL` -> `VITE_DOCS_SITE_URL`
- `FORMS_PUBLIC_URL` -> `VITE_CONTACT_API_URL`
- `STREAMING_INGEST_URL` -> `VITE_STREAMING_INGEST_URL`
- `STREAMING_PLAY_URL` -> `VITE_STREAMING_PLAY_URL`
- `STREAMING_EDGE_URL` -> `VITE_STREAMING_EDGE_URL`
- `FROM_EMAIL` -> `VITE_CONTACT_EMAIL`
- `ABUSE_EMAIL` -> `VITE_ABUSE_EMAIL` (defaults to `abuse@frameworks.network`)
- `TURNSTILE_AUTH_SITE_KEY` -> `VITE_TURNSTILE_AUTH_SITE_KEY`
- `TURNSTILE_FORMS_SITE_KEY` -> `VITE_TURNSTILE_FORMS_SITE_KEY`

Product constants (GITHUB_URL, LIVEPEER_URL, streaming ports/paths, BRAND_NAME, etc.) are hardcoded in `packages/site-config/index.ts`, not derived from env.

### Kafka client/group wrappers

Services use generic `KAFKA_CLIENT_ID` and `KAFKA_GROUP_ID`, with service-specific defaults kept in code.

Recommendation:

- Keep service defaults in code.
- Only override generic `KAFKA_CLIENT_ID` or `KAFKA_GROUP_ID` when needed.
- Do not add per-service Kafka wrapper variables back into base env, compose, or generated env.

## High-Value Cleanup Targets

### Media-cell durable state

- `HELMSMAN_STATE_DIR` is required durable local state, separate from
  `HELMSMAN_STORAGE_LOCAL_PATH`. It owns ConfigSeed, trigger WAL, ingest fences,
  node identity, processing overrides, and the media-control completion outbox.
  Container production maps it to `/data/state`; native roles render the
  platform-specific persistent path.
- `FRAMEWORKS_TRIGGER_WAL_DIR` is an optional explicit override beneath a
  durable filesystem. When omitted, Helmsman uses
  `<HELMSMAN_STATE_DIR>/trigger-wal`; there is no cache or `/tmp` fallback.
- `FRAMEWORKS_CONTROL_OUTBOX_DIR` optionally overrides the completion outbox;
  production uses `<HELMSMAN_STATE_DIR>/control-outbox`. The control package has
  a user-cache/temporary fallback for direct library and test use, but Helmsman
  production startup rejects an empty `HELMSMAN_STATE_DIR` before that path can
  be used.
- In the shared deployment secret input, `FOGHORN_STATE_ENCRYPTION_KEY` is a
  32-byte hex root. The CLI derives a distinct cell key with HKDF and renders
  that result under the same variable name only to Foghorn. Replicas in one
  control cell receive the same derived key; different cells do not. This lets
  HA replicas read credential-bearing local obligations without giving one
  cell the key for another cell. Admission payloads are v2 row-bound
  ciphertext. Foghorn automatically migrates legacy plaintext/v1 obligations;
  `foghorn_admission_payload_crypto_total{format,result}` is the completion
  signal, not an operator-managed compatibility flag.
- Production lifecycle commands require stable operator-supplied shared
  secrets. Development provisioning generates missing shared secrets once and
  stores only those generated values in
  `.frameworks/dev-generated-secrets.env` beside the local manifest with mode
  `0600`; later provision/apply/diff/upgrade/restart invocations reuse them.
- `HELMSMAN_ROTATE_NODE_IDENTITY` is not a steady-state operator toggle. The
  provisioning flow renders it only for an explicit token-backed
  `--force-reenroll` recovery. Helmsman binds that request to a hash of the
  fresh enrollment token, keeps the replacement key stable across retries,
  and records completion after Foghorn accepts the registration. A persisted
  flag with the same token cannot rotate the key again on restart.

These are the best no-behavior-change cleanup candidates:

1. Document `.env` as generated and stop treating it as an editable contract.
2. Keep backend runtime checks on `BUILD_ENV` and avoid introducing parallel environment selectors.
3. Keep real operator-owned keys covered by examples and operator docs: shared gRPC TLS keys, `ACME_ENV`, `CERT_ISSUANCE_TOKEN`, `FEDERATION_ENABLED`, `RERANKER_API_URL`, `TURNSTILE_FAIL_OPEN`, and mesh-specific TLS names such as `QUARTERMASTER_GRPC_TLS_SERVER_NAME` / `NAVIGATOR_GRPC_TLS_SERVER_NAME`.
4. Trim env-file-only drift that is not read by application code and is not a configgen source. Review items like unused compose-only wrappers separately from real dead keys.
5. Keep feature-heavy domains isolated: Skipper AI, x402/crypto settlement, Navigator CA import, and Privateer mesh should not leak more shared globals than necessary.

## Concrete Keep / Derive / Phase Out

### Keep as canonical editable inputs

These should remain the human-edited source of truth:

- Topology: `POSTGRES_HOST`, `POSTGRES_PORT`, `POSTGRES_DB`, `CLICKHOUSE_HOST`, `CLICKHOUSE_HTTP_PORT`, `CLICKHOUSE_NATIVE_PORT`, `KAFKA_HOST`, `KAFKA_PORT`
- Public URLs: `GATEWAY_PUBLIC_URL`, `WEBAPP_PUBLIC_URL`, `MARKETING_PUBLIC_URL`, `DOCS_PUBLIC_URL`, `FORMS_PUBLIC_URL`
- Billing routing: `PAYMENT_CARD_PROVIDER` (`stripe` or `mollie`) when both providers are fully configured; omit it when only one is ready
- Service placement: `*_HOST`, `*_PORT`, `*_GRPC_PORT`
- Shared runtime: `BUILD_ENV`, `GIN_MODE`, `LOG_LEVEL`, `ALLOWED_ORIGINS`, `TRUSTED_PROXY_CIDRS`
- Shared secrets: `JWT_SECRET`, `PASSWORD_RESET_SECRET`, `SERVICE_TOKEN`, `FIELD_ENCRYPTION_KEY`, `FIELD_ENCRYPTION_PREVIOUS_KEYS`, the migration-only read channel `FIELD_ENCRYPTION_LEGACY_SECRETS`, `USAGE_HASH_SECRET`, `TELEMETRY_TOKEN_SECRET`
- Shared TLS: `GRPC_ALLOW_INSECURE`, `GRPC_TLS_CA_PATH`, `GRPC_TLS_CERT_PATH`, `GRPC_TLS_KEY_PATH`
- Per-client TLS authority overrides: `<SERVICE>_GRPC_TLS_SERVER_NAME`

### Derive instead of editing directly

These are outputs and should not be treated as first-class editable config:

- `DATABASE_URL`
- `KAFKA_BROKERS`
- `COMMODORE_URL`, `QUARTERMASTER_URL`, `PURSER_URL`, `PERISCOPE_QUERY_URL`, `PERISCOPE_INGEST_URL`, `MISTSERVER_URL`, `MISTSERVER_HTTP_URL`, `HELMSMAN_WEBHOOK_URL`
- `COMMODORE_GRPC_ADDR`, `QUARTERMASTER_GRPC_ADDR`, `PURSER_GRPC_ADDR`, `PERISCOPE_GRPC_ADDR`, `SIGNALMAN_GRPC_ADDR`, `DECKHAND_GRPC_ADDR`, `SKIPPER_GRPC_ADDR`
- `GATEWAY_MCP_URLS`, `GATEWAY_MCP_URL` (derived from Bridge mesh hosts for Skipper)
- `FOGHORN_CONTROL_ADDR`, `FOGHORN_PUBLIC_HTTP_BIND_ADDR`, `FOGHORN_INTERNAL_HTTP_PORT` (default `18027`), `FOGHORN_INTERNAL_HTTP_BIND_ADDR`, `FOGHORN_INTERNAL_GRPC_BIND_ADDR`, `FOGHORN_EXTERNAL_GRPC_BIND_ADDR`, `FOGHORN_RELAY_ADVERTISE_ADDR`
- `HELMSMAN_BIND_ADDR`, `HELMSMAN_MANAGEMENT_BIND_ADDR`, `HELMSMAN_MANAGEMENT_PORT` (default `18017`)
- All `VITE_*` (derived by configgen from canonical public URLs)
- `AUTH_PUBLIC_URL` (derived from `GATEWAY_PUBLIC_URL + /auth`)

> Foghorn's HTTP balancer base (the value MistServer's `balance:<base>` source consumes on every edge) is not an environment variable on Helmsman. Foghorn derives it from the edge node's resolved cluster as `https://foghorn.<cluster>.<root-domain>` and ships it to every connected edge over the gRPC `ConfigSeed` stream. Navigator backs that name with the `cluster:<cluster>` TLS bundle, which covers both `<cluster>.<root-domain>` and `*.<cluster>.<root-domain>` so Bunny's cluster apex, `foghorn.<cluster>`, per-service records, and per-node edge records share one refreshed certificate source. `FOGHORN_PUBLIC_BASE` / `FOGHORN_HOST` are fallback escape hatches for deployments without managed cluster DNS.

### Canonical environment selectors

Use `BUILD_ENV` as the repo-wide selector. Keep `NODE_ENV` only where frontend tooling requires it.

### Kafka override rule

Keep service defaults in code and only override generic `KAFKA_CLIENT_ID` or `KAFKA_GROUP_ID` when a deployment actually needs it.

### Keep covered in examples/docs because code really reads them

These are real operator-owned inputs that should stay covered by env examples and operator docs:

- `GRPC_ALLOW_INSECURE`
- `GRPC_TLS_CA_PATH`
- `GRPC_TLS_CERT_PATH`
- `GRPC_TLS_KEY_PATH`
- `<SERVICE>_GRPC_TLS_SERVER_NAME`
- `GRPC_TLS_PKI_DIR`
- `ACME_ENV`
- `CERT_ISSUANCE_TOKEN`
- `BUNNY_API_KEY`
- `NAVIGATOR_GOOGLE_TRUST_EAB_KID`
- `NAVIGATOR_GOOGLE_TRUST_EAB_HMAC_KEY`
- `FEDERATION_ENABLED`
- `RERANKER_API_URL`
- `TURNSTILE_FAIL_OPEN`
- `QUARTERMASTER_GRPC_TLS_SERVER_NAME`
- `NAVIGATOR_GRPC_TLS_SERVER_NAME`
- Crypto settlement/custody inputs documented in the operator guide, including
  `X402_FACILITATOR_*`, optional `CDP_API_KEY_*`, `CRYPTO_SCAN_START_BLOCK_*`,
  `CRYPTO_TREASURY_*`, and `CRYPTO_SWEEP_RELAYER_PRIVATE_KEY_*`. Canonical env
  inputs and Purser's Compose environment must be updated together when this
  set changes. Purser always uses consensus `finalized` heads for
  credit-releasing operations; this is not operator-configurable.

### Naming collisions already cleaned up

ClickHouse naming used to be a confusing area, but the current configgen surface keeps the editable and derived forms split:

- `CLICKHOUSE_HOST` remains the canonical host-only input.
- `CLICKHOUSE_ADDR` is the derived native ClickHouse `host:port` runtime address.
- `CLICKHOUSE_PORT` is the derived HTTP port alias from `CLICKHOUSE_HTTP_PORT`.
- Navigator endpoints are now split cleanly between `NAVIGATOR_GRPC_ADDR` and `NAVIGATOR_HTTP_URL`

## Practical Rule

When adding a new variable, decide this first:

1. Is it canonical operator input?
2. Can it be derived from existing canonical input?
3. Is it only a service-local override?

If the answer is "derived", it should not become another hand-maintained env key.
