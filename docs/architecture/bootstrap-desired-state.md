# Bootstrap Desired State

> The contract between the operator CLI, GitOps, and the per-service `<service> bootstrap`
> commands. This document defines the YAML schema, ownership boundaries, layered
> composition, and drift policy. The file carries no schema-version field — each
> service decodes with `KnownFields(true)`, so unknown or typo'd fields fail parse.
> If a real on-the-wire break shows up, we add a `schema:` integer at that
> moment, not preemptively.

## Most clusters do not need a handwritten overlay

The CLI derives almost all bootstrap state from the cluster manifest (`cluster.yaml` plus
SOPS-encrypted host inventory). For a standard platform deployment, the rendered
desired-state file is produced from the manifest alone: `cluster provision` works
end-to-end with zero overlay file.

Operators only author an overlay when they need to express something the manifest cannot
safely infer: extra customer tenants, custom billing tiers, declarative operator users,
private-cluster overrides. The overlay lives in `gitops/clusters/<id>/bootstrap.yaml` by
default and is referenced from the manifest via `bootstrap_overlay: <relative path>`.

---

## Layered composition

Five explicit layers compose the bootstrap state. Each has a different owner, lifecycle,
and visibility:

| #   | Layer                          | Owner                                 | Lifecycle                                 |
| --- | ------------------------------ | ------------------------------------- | ----------------------------------------- |
| 1   | Schema migrations              | per-service migrations                | per-deploy, run before service boots      |
| 2   | Static service catalog         | service binary (embedded)             | versioned with the binary                 |
| 3   | Manifest-derived desired state | CLI renderer                          | per-cluster, regenerated each provision   |
| 4   | GitOps overlay                 | hand-authored, committed in `gitops/` | per-cluster, optional                     |
| 5   | Secret refs                    | SOPS / env / CLI flag                 | resolved at execute time, never committed |

The CLI renders **layers 3 + 4 + resolved 5** into the rendered desired-state file.
Layer 2 is **not** in the file — service binaries ship their own catalog (e.g. Purser's
billing tiers) and merge it at execute time. Layer 1 is a separate concern (DB
migrations) that runs before the service boots.

### Merge precedence

`derived ← overlay ← secret refs resolved`

- The overlay can **add** items the manifest did not express (e.g. a new customer tenant).
- The overlay can **override** mutable fields on items the manifest did express, but only
  when the field is marked overridable (see drift policy per resource below). Stable keys
  cannot be overridden silently — fail loud unless the overlay carries an explicit
  `override: true` marker.
- Secret refs in either layer are resolved into concrete values at render time. The
  rendered file may contain plaintext secrets; it is mode `0600`, not committed, and
  removed after use.

---

## Domain ownership

Each resource type in the rendered file is owned by exactly one service. Bootstrap
subcommands write only to their owner's tables; cross-service writes happen through the
owning service's gRPC API.

| Domain                             | Owner         | Examples                                                                                                                                                                             |
| ---------------------------------- | ------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| User identity                      | Commodore     | user row, password hash, role/permissions, wallet identity, verification state                                                                                                       |
| Tenant identity & cluster topology | Quartermaster | tenant row, attribution, primary/official cluster ids, infrastructure clusters, nodes, mesh config, service registry, ingress sites, TLS bundles, `tenant_cluster_access`            |
| Billing & entitlement              | Purser        | billing tiers (catalog), `cluster_pricing`, subscriptions, prepaid/postpaid balances. Purser turns subscription state into Quartermaster `tenant_cluster_access` rows by calling QM. |

**Cluster owner is a tenant, not a user.** A "customer account" therefore comprises three
things across three services: a Quartermaster tenant shell, a Purser billing+access
reconcile (after clusters and pricing exist), and a Commodore user attached to the tenant.

Quartermaster's ownership of tenant identity extends past bootstrap into runtime
intent: tenant aliases and custom domains are decided in Quartermaster and handed to
Navigator through durable, transactionally-enqueued outboxes
(`navigator_tenant_alias_outbox`, `navigator_custom_domain_outbox`) plus a periodic
backstop reconciler. Bootstrap never writes those tables; the pipeline is documented
in `navigator-aliases.md`.

---

## Top-level shape

```yaml
quartermaster:
  system_tenant: { ... }
  tenants: [ ... ]                 # customer-tenant shells from overlay
  clusters: [ ... ]                # owner_tenant ref resolves against tenants above
  nodes: [ ... ]
  mesh: { ... }
  ingress:
    tls_bundles: [ ... ]
    sites: [ ... ]
  service_registry: [ ... ]
  system_tenant_cluster_access:    # post-cluster reconcile (see plan §System-tenant timing)
    default_clusters:        true
    platform_official_clusters: true

purser:
  cluster_pricing: [ ... ]         # one row per cluster that declares pricing
  customer_billing: [ ... ]        # explicit tenant-to-tier billing links

commodore:
  # users live under accounts (see below); the commodore: section carries
  # operator-owned stream declarations.
  pull_streams: [ ... ]            # stable key: playback_id → commodore.stream_pull_sources
  mist_native_streams: [ ... ]     # stable key: playback_id → commodore.streams + stream_mist_sources

accounts:
  - kind: system_operator
    tenant: { ref: quartermaster.system_tenant }
    users: [ ... ]
  - kind: customer
    tenant: { ref: quartermaster.tenants[<alias>] }
    users: [ ... ]

machine_services: [ ... ]          # platform services per mesh machine, derived only
```

The `accounts:` array creates users for a tenant. Billing tier membership is
tenant-level state and is declared under `purser.customer_billing`. The
`commodore bootstrap` subcommand reconciles all three Commodore-owned slices:
`accounts[*].users`, `commodore.pull_streams`, and `commodore.mist_native_streams`. The CLI renderer
validates intra-file references, then the service-specific bootstrap commands
reconcile their owned sections. Use `<service> bootstrap --check --file`
to validate rendered input with its owning service.

---

## Section: `quartermaster`

### `system_tenant`

```yaml
system_tenant:
  alias: frameworks # stable key — the canonical alias; reserved
  name: FrameWorks
  primary_color: "#6366f1"
  secondary_color: "#f59e0b"
```

The rendered file does **not** carry the Quartermaster tenant UUID. Service bootstrap
subcommands resolve aliases to UUIDs via QM's persisted alias mapping at apply time,
so re-runs always find the same tenant by alias.

| Field             | Stable | Source                                                                                                                                                   |
| ----------------- | ------ | -------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `alias`           | yes    | Hardcoded `frameworks` for the system tenant. Drift = fail.                                                                                              |
| `name`, colors    | no     | Manifest defaults; overlay can override.                                                                                                                 |
| `deployment_tier` | —      | Insert-only seed (defaults `free`). Purser owns the column afterwards (stamps the billing `tier_name`); bootstrap never rewrites it on existing tenants. |

### `tenants` (customer/private cluster owners)

```yaml
tenants:
  - alias: northwind # stable key — operator-chosen, hand-readable
    name: Northwind Traders
    deployment_tier: regional
```

Stable key: `alias`. The `frameworks` alias is reserved for the system tenant and
cannot be used here. Drift = fail. Name and colors update-on-drift;
`deployment_tier` is an insert-only seed (Purser owns it afterwards).

**Consumer obligation**: `quartermaster bootstrap` must persist the alias → UUID
mapping in QM-owned storage (e.g. a `quartermaster.bootstrap_tenant_aliases` table
keyed by alias) so re-runs find the same tenant. Name-based fallback is rejected
because names are mutable.

Customer tenants only appear when the overlay declares them. Most provisions have no
`tenants:` entries (the system tenant is separate above).

### `clusters`

```yaml
clusters:
  - id: media-central-primary
    name: Media Central Primary
    type: central # central | edge
    region: eu-central
    owner_tenant: { ref: quartermaster.system_tenant } # references system_tenant.id or tenants[*].id
    is_default: true
    is_platform_official: true
    base_url: https://frameworks.network
    mesh:
      cidr: 10.99.0.0/16
      listen_port: 51820
```

| Field                               | Stable | Notes                                                                                                        |
| ----------------------------------- | ------ | ------------------------------------------------------------------------------------------------------------ |
| `id`                                | yes    | Drift = fail.                                                                                                |
| `mesh.cidr` (when cluster exists)   | yes    | Drift = fail; mesh CIDR change is a re-provision, not an update.                                             |
| `name`, `region`, `base_url`, flags | no     | Update-on-drift.                                                                                             |
| `mesh.listen_port`                  | no     | Update-on-drift; verify nodes still reach each other.                                                        |
| `owner_tenant`                      | yes    | TenantRef. Drift = fail. Reassigning cluster ownership is a deliberate operation, not a bootstrap reconcile. |

Default-cluster uniqueness is enforced **inside the same transaction** as the
Quartermaster bootstrap cluster upsert.

### `nodes`

```yaml
nodes:
  - id: core-eu-1
    cluster_id: core-central-primary
    type: core # core | edge
    external_ip: 203.0.113.10
    wireguard:
      ip: 10.99.0.1
      public_key: <pubkey>
      port: 51820
```

`id` is the probe key. Stable: `external_ip`, `wireguard.ip`, `wireguard.public_key` —
drift on any of these = fail; `frameworks mesh wg record` changes them. `cluster_id` is not unconditionally
stable: for nodes bootstrap owns (`gitops_seed` / `adopted_local`) the reconciler moves
the node to the desired cluster (`moveBootstrapOwnedNodeCluster`); drift fails only for
`runtime_enrolled` nodes.

Rows inserted here get `enrollment_origin = gitops_seed`. The reconciler only owns
nodes whose origin is `gitops_seed` or `adopted_local`; nodes that joined at runtime
via a bootstrap token (`runtime_enrolled`) are never moved or rewritten by bootstrap.
The provenance model and the `mesh reconcile --write-gitops` adoption/promotion flow
are documented in `node-enrollment.md`.

### `mesh`

```yaml
mesh:
  cidr: 10.99.0.0/16
  listen_port: 51820
  manage_hosts_file: true
```

Per-cluster mesh state. Stable on `cidr`. Listen port update-on-drift.

### `ingress.tls_bundles`

```yaml
ingress:
  tls_bundles:
    - id: wildcard-frameworks-network
      cluster_id: media-central-primary
      domains: ["*.frameworks.network", "frameworks.network"]
      issuer: lets-encrypt
      email: info@frameworks.network
```

Stable: `id`. All other fields update-on-drift.

Auto-derived bundles are rendered with `issuer: navigator` and a required
contact email resolved from shared env in this order: `TLS_BUNDLE_EMAIL`,
`ACME_EMAIL`. Explicit `tls_bundles` entries carry their own `email`; a missing
email is invalid.

### `ingress.sites`

```yaml
ingress:
  sites:
    - id: bridge-media-central-primary
      cluster_id: media-central-primary
      node_id: regional-eu-1
      domains: ["bridge.frameworks.network"]
      tls_bundle_id: wildcard-frameworks-network
      kind: http
      upstream: { host: 10.99.0.5, port: 18008 }
```

Stable: `id`. Domain list update-on-drift. Upstream change update-on-drift but logged.

### `service_registry`

```yaml
service_registry:
  - service_name: chandler
    type: chandler
    protocol: http # http | grpc | tcp | kafka — sourced from servicedefs
    cluster_id: media-central-primary
    node_id: regional-eu-1
    port: 18020
    health_endpoint: /health
    metadata: { region: eu-central }
```

Stable: `(service_name, node_id)` pair. Update-on-drift for port / health / metadata.

Multi-host services emit one row per host. Cluster id is resolved per host
(`manifest.HostCluster(node)`), so a service deployed across hosts in different
clusters produces one cluster-correct row per host.

`metadata` is rendered authoritatively from the manifest. The bootstrap reconciler
writes it as-is and must not enrich it from on-host state — if a service needs
values that only exist at apply time, model them as SecretRef-backed fields in the
schema, not as silent runtime reads.

**Kafka brokers** register at their SASL listener, the manifest's broker port
plus two, with `protocol: kafka`. The manifest port is the PLAINTEXT listener,
which a cluster closes once authentication is enforced. The health poller
sends one ApiVersions request, which a SASL listener answers before
authentication, and marks the broker healthy only on a Kafka answer.

**livepeer-gateway** service-registry metadata contains only per-instance
invariants such as `public_port`, `public_scheme`, and `wallet_address`.
Quartermaster synthesizes `public_host` inside `DiscoverServices` from the
requested logical media-cluster assignment, so one physical gateway pool can
serve multiple media clusters without storing one static host on the instance.
Purser's deposit monitor reads `wallet_address` to credit tenant deposits.

`public_port` is the manifest service port.

Admin / CLI port endpoints (default `:7935`, container-local in Docker mode) are
intentionally **not** modeled here — operator transport (SSH tunnel, ansible-local
exec, `docker exec`) is the right path for admin operations, not public service
discovery.

**`wallet_address` is required for every `livepeer-gateway` service-registry
entry.** Purser's deposit monitor
(`api_billing/internal/handlers/livepeer_deposit.go`'s
`LivepeerDepositMonitor.discoverGatewayAddresses`) skips any gateway whose
registry metadata lacks it. The renderer resolves `wallet_address` in this
order:

1. The livepeer-gateway service's `config.eth_acct_addr` /
   `config.LIVEPEER_ETH_ACCT_ADDR` in `cluster.yaml`.
2. The operator's shared env (typically `gitops/config/<profile>.env`),
   keyed `LIVEPEER_ETH_ACCT_ADDR` or `eth_acct_addr`.

Validation rejects any livepeer-gateway entry without a resolved
`wallet_address`, so a misconfigured manifest fails at render time rather
than silently dropping deposit monitoring at runtime.

### `system_tenant_cluster_access`

```yaml
system_tenant_cluster_access:
  default_clusters: true # subscribe system tenant to every is_default cluster
  platform_official_clusters: true # and every is_platform_official cluster
```

Reconciled **after** clusters exist (per plan §System-tenant timing). Idempotent upsert
against `tenant_cluster_access`. No customer access is reconciled here — Purser owns
that.

---

## Section: `machine_services`

```yaml
machine_services:
  - node_id: core-eu-1
    services: [commodore, privateer, quartermaster]
```

The CLI derives which FrameWorks services the manifest runs on each mesh machine
(`cli/pkg/bootstrap/machine_services.go`); an overlay cannot change it. Managed
dependencies and host infrastructure are not listed. Every machine runs
Privateer, so a machine with only a database has a list too.

`quartermaster bootstrap` stores the list in
`infrastructure_nodes.platform_services`. It empties the list of a node that is in
the file without an entry, and leaves nodes that are not in the file alone.
`node-enrollment.md` describes what the list decides.

It is a top-level section because `quartermaster:` is decoded strictly: a
Quartermaster release that does not know the section skips it.

A machine that runs Quartermaster gets no entry while Quartermaster or another
service that registers itself runs there in a container. Quartermaster sees such a
service at a container address and could not tell that it is on this machine.

---

## Section: `purser`

### `cluster_pricing`

```yaml
cluster_pricing:
  - cluster_id: media-central-primary
    pricing_model: metered
    required_tier_level: 2
    allow_free_tier: false
    base_price: "29.00"
    currency: USD
    metered_rates:
      delivered_minutes:
        model: tiered_graduated
        unit_price: "0.00055"
        included_quantity: "0"
    default_quotas: { ... }
```

Stable: `cluster_id`. `pricing_model` is update-on-drift. Every other field changes on an
existing row only when the entry sets it, so values the cluster owner set (price, currency,
rates, required tier level, free-tier access, quotas) survive a release. A `currency` change
over stored rates the entry does not replace is refused, because rating would read the same
numbers in the new currency. A new row gets the defaults for fields the entry leaves out:
`0.00`, `EUR`, no rates, tier level `0`, no free-tier access, no quotas. The Stripe columns
are never written here.

Source: derived from `cluster.yaml`'s `clusters[*].pricing` (existing
`ClusterPricingConfig` at `cli/pkg/inventory/types.go:80`). Overlay can add or override.

**Validation invariant** (checked by `purser bootstrap validate`): every cluster with
`is_platform_official: true` in Quartermaster must have a `cluster_pricing` row here.
Failure = non-zero exit, structured error on stderr.

### `customer_billing`

```yaml
customer_billing:
  - tenant: { ref: quartermaster.tenants[northwind] }
    model: prepaid # prepaid | postpaid
    tier: developer # ref into Purser catalog (built-in or overlay-added)
    entitlement_overrides: {} # optional per-subscription JSON entitlement values
    cluster_access: derived # derived from tier eligibility + is_platform_official
```

Operators declare explicit rows here when a tenant needs billing tier membership
and media-cluster entitlement, including `quartermaster.system_tenant`. Account
entries create users; tenant-to-tier links belong in Purser desired state.

An optional `operator_grant` declares a billing arrangement:

```yaml
operator_grant:
  base_fee: "0"
  waive_usage: true
  reason: "Operator API and stream test account"
  # until: "2026-12-31" # optional absolute expiry, through this UTC day
```

`base_fee` is a non-negative EUR amount with at most eight integer digits and two decimals. `collection`
is `provider` by default, or `invoice` for manual collection. A zero base fee
with waived usage needs no payment provider. Provider subscriptions must be
cancelled before overriding their base fee. The declared tier is permanent, so
bootstrap grants have no fallback tier. When a grant ends, collection readiness again gates rated API work;
existing postpaid media admission is unchanged. Use the operator CLI for a trial that restores the
previous tier.

Reapplying identical grants does not rewrite their start time or emit another
audit event. Omitting `operator_grant` preserves grants created through the CLI.
An expired declaration is inert, including when a later CLI grant exists.
A live declaration owns the grant and logs replacements of CLI arrangements.
Existing billing phases close before grant pricing changes. Renewing only the
deadline keeps the current phase open. A pending expiry is ended through the runtime
billing boundary before applying a live declaration. A tenant whose expiry cannot
complete is reported and deferred while other tenants reconcile. Dry-run leaves
pending expiries untouched and reports those tenants as deferred. Other preparation
or collection prerequisites can refuse a change without committing.

Stable: `tenant.ref`. Update-on-drift for `tier` and declared
`entitlement_overrides`. `model` is applied when the subscription is created;
a different `model` for an existing tenant is refused, because a switch
between prepaid and postpaid closes the running period with a statement or
invoice. This also applies when expiry restored a fallback on a different
billing model. Use `frameworks admin billing set-tier` to make the switch, then
update the desired state.

When this reconciles, Purser resolves the tenant alias to a UUID, writes the
tenant's billing/subscription state, and emits post-commit access grants for the
tier's eligible platform-official clusters. Those grants call Quartermaster's
service-token `BootstrapClusterAccess` primitive.

When a tenant is deferred, healthy tenants commit and `purser bootstrap` exits
non-zero. Release apply therefore stops before the Commodore accounts step.
Correct the reported tier, grant or dependency failure and re-run release apply.
If expiry restored a different billing model, first run `frameworks admin billing
set-tier` with the declared tier and a reason, then re-run. This uses the normal
billing transition, including status, balances, credits and closing documents.

---

## Section: `accounts`

The account section is the cross-service coordination surface. Each entry references a
tenant and attaches users to it. An account entry carries no billing: a customer tenant's
billing is declared once in `purser.customer_billing`, and validation refuses an
account `billing.model` other than `none`.

### `kind: system_operator`

```yaml
accounts:
  - kind: system_operator
    tenant:
      ref: quartermaster.system_tenant
    users:
      - email: ops@example.com
        role: owner
        first_name: Platform
        last_name: Ops
        password_ref: { sops: gitops/secrets/ops.env, key: OPS_PASSWORD }
```

Operator accounts skip Purser by design. Commodore reconciles the user; tenant
verification goes through Quartermaster (existing `CreateUserInTenant` flow at
`api_control/internal/grpc/server.go:6879`, with auth check stripped in the bootstrap
reconciler).

### `kind: customer`

```yaml
accounts:
  - kind: customer
    tenant:
      ref: quartermaster.tenants[northwind]
    users:
      - email: admin@northwind.example
        role: owner
        password_ref: { sops: ..., key: NORTHWIND_OWNER_PASSWORD }
        wallet: "0x0000000000000000000000000000000000000001" # optional
purser:
  customer_billing:
    - tenant: { ref: quartermaster.tenants[northwind] }
      model: prepaid
      tier: payg
      cluster_access: derived
```

Customer accounts are reconciled during provision, finalize, and release apply. The ordering is: tenant shell (QM step 2) →
clusters (QM step 2) → cluster_pricing (Purser step 3) → customer_billing (Purser step 3,
calls QM `BootstrapClusterAccess` for eligible platform clusters) → user (Commodore
step 4).

`cluster release apply` runs `commodore bootstrap --accounts-only` after the
Purser bootstrap. It never resets existing passwords or reconciles stream
fixtures. The rendered accounts and secret references are validated before the
release mutates the cluster.

### User reconciliation (idempotent)

Commodore reconciler semantics for any user under `accounts[*].users`:

- Probe by `(tenant_id, email)` — the lookup itself is tenant-scoped.
- If found with matching `role`, `first_name`, `last_name`, `permissions`, and
  `platform_operator` → no-op.
- If found with mismatched mutable fields → update.
- If the user exists in a **different** tenant, the tenant-scoped probe misses and the
  resulting INSERT fails loud against the global case-insensitive unique index
  `idx_commodore_users_email_ci`. Bootstrap does not silently move users between
  tenants.
- Password is rewritten only when the desired-state file declares
  `reset_credentials: true` on the user **and** the bootstrap subcommand is invoked with
  `--reset-credentials`.

### Account user wallet

`wallet` on an account user is an Ethereum address (`0x` followed by 40 hex
characters) that Commodore links to the user for wallet sign-in, so a QA or
automation account can sign in headlessly with the matching key. The address is
public, so it lives in the committed common layer next to `role` and
`platform_operator`; the private key stays with whoever signs in. Rendering
refuses a malformed address and an address declared for two users.

Commodore reconciles the link after the user:

- Not linked anywhere → linked to this user. An otherwise unchanged user is
  reported as updated.
- Already linked to this user → no-op.
- Linked to another user → left in place and reported as deferred under
  `<tenant ref>/<email>/wallet` with a warning. Bootstrap never moves a wallet
  between users, and the deferral makes the accounts step exit non-zero until
  the other user's link is removed or the declaration changes.
- Removing `wallet` from the declaration leaves an existing link in place.

Like the rest of the accounts bootstrap, a link made here emits no service
event, so it records no `wallet_linked` auth event.

---

Creating a declared user in a permanently closed tenant defers that user and
reports the account. Healthy accounts commit, and bootstrap exits non-zero so
the closed user declaration can be removed before release apply is retried.

## Section: `commodore`

### `source_location` on `pull_streams` and `mist_native_streams`

Where an operator-declared stream's source may run is declared as `source_location`:

```yaml
commodore:
  pull_streams:
    - playback_id: warehouse-cam
      owner_tenant: { ref: quartermaster.tenants[northwind] }
      title: Warehouse Camera
      source_uri_ref: { sops: gitops/secrets/northwind.env, key: WAREHOUSE_CAM_URI }
      enabled: true
      source_location:
        clusters: [northwind-private-eu] # manifest cluster keys
        nodes: [northwind-edge-1] # optional: manifest host keys inside a listed cluster
        avoid_nodes: [northwind-edge-3] # optional: hosts the source must never run on
  mist_native_streams:
    - playback_id: demo
      owner_tenant: { ref: quartermaster.system_tenant }
      # ...
      source_location:
        clusters: [media-eu-1] # exactly one cluster
```

- An absent `source_location` is ANY: a public pull source may run on any media cluster. A
  `source_uri` with a private or multicast address, or one that may open a port on the edge (every
  `tsudp://`, SRT that is not a plain caller, `rist://@`), requires `clusters`. Every listed cluster
  must declare `allow_private_pull_sources: true` and either belong to the stream's `owner_tenant` or
  have class `tenant_private` or `third_party_marketplace`.
- `nodes` and `avoid_nodes` require `clusters`. Each entry must be a manifest host with a node
  identity whose cluster is listed; a host cannot be in both lists. `nodes` narrows its own
  cluster only, so a location can allow every node of one cluster and two nodes of another.
- `mist_native_streams` require exactly one cluster.
- The retired `allowed_cluster_ids` key is rejected at render, and by `commodore bootstrap` on a
  stale rendered file, with a message naming `source_location`.

The renderer maps each node to its cluster and emits
`source_location: {clusters: [{cluster_id, node_ids}], avoid_node_ids}`. After the pull and
Mist-native stream rows are reconciled in the same transaction, `commodore bootstrap` writes each
location as that stream's own ingest placement rules through the placement store's system path
(actor `system:bootstrap`): one allow alternative per cluster, restricted to its nodes when listed,
and one deny selector for avoided nodes. The comparison runs under the placement locks and an
unchanged location writes nothing; the result is printed as
`stream source_locations: updated=N noop=N`, including under `--dry-run`. Bootstrap owns the
placement of the streams it declares: it replaces own ingest constraints that the API would report
as CUSTOM, and keeps ingest preferences and serve rules. The listed clusters are also mirrored into
the source's `allowed_cluster_ids` column while the pin columns exist.

Declared streams belong to the system tenant or the named customer tenant. A stream's authority is
compiled with node selectors only once its tenant authority is at placement schema 3, which
requires every target media cell to attest node placement. Before opening its transaction,
`commodore bootstrap` therefore runs the API's node selector gate for every owner whose declared
locations name nodes (`node_ids` or `avoid_node_ids`): every media cell the owner's tenant
authority targets must attest node placement, re-asked directly when a stored attestation is
missing, and a customer tenant may name only nodes of edge clusters it owns (the system tenant may
name any node). A refusal exits non-zero before any write, under apply and `--dry-run` alike, and
names the requirement: upgrade Foghorn in every cell, then rerun bootstrap. `--check` is offline;
it lists each stream whose location names nodes as needing node placement at apply.

---

## Secret references

Any field carrying a secret value uses a reference, never a literal in committed files:

```yaml
password_ref:
  sops: gitops/secrets/ops.env # SOPS-encrypted file (env or yaml format)
  key: OPS_PASSWORD # field within the decrypted file
```

Other supported forms:

```yaml
password_ref: { env: OPS_PASSWORD }              # environment variable
password_ref: { file: /run/secrets/ops_password } # local file (mode 0400 expected)
password_ref: { flag: bootstrap-admin-password } # CLI flag at render time
```

The CLI resolves all `*_ref` fields at render time. The rendered file (which contains
plaintext) is written `0600` to a temp path, uploaded via Ansible, consumed by the
service binary, and removed.

---

## Apply-time invariants

When `<service> bootstrap` runs against a rendered file, it enforces:

1. **Section presence is optional but typed.** A bootstrap file with no `purser:` section
   is valid for `purser bootstrap` (no-op). A bootstrap file with `purser: null` is also
   valid. A bootstrap file with `purser: {}` is also valid (empty cluster_pricing).
2. **Reference integrity:** every `clusters[*].owner_tenant.ref`, every
   `accounts[*].tenant.ref`, every `customer_billing[*].tenant.ref` resolves to a
   tenant present in the same file.
3. **Drift on stable keys = non-zero exit** with the exact field path in the structured
   error.

---

## Validation surface

The rendered file is exercised through:

- `<service> bootstrap --check --file <path>` — schema parse + reference integrity, no
  DB connection. Always available, always cheap.
- `<service> bootstrap --dry-run --file <path>` — full reconcile inside a transaction
  that rolls back. Prints the change set.
- `<service> bootstrap validate` — cross-service post-state invariants. No file
  input — the subcommand queries the service's own DB and sibling services' gRPC.
  Available only for services that own a real cross-service invariant. Today Purser
  exposes this and checks that every platform-official cluster reported by
  Quartermaster has a Purser pricing row. Services without such an invariant do not
  expose a `validate` subcommand.

---

## Examples

### Minimal platform — derived only, no overlay

A standard `cluster provision` against a manifest with one central cluster and an
optional `--bootstrap-admin-email` flag produces a rendered file equivalent to:

```yaml
quartermaster:
  system_tenant:
    alias: frameworks
    name: FrameWorks
  clusters:
    - id: core-central-primary
      name: Core Central Primary
      type: central
      owner_tenant: { ref: quartermaster.system_tenant }
      is_default: true
      is_platform_official: true
      base_url: https://frameworks.network
      mesh: { cidr: 10.99.0.0/16, listen_port: 51820 }
  nodes:
    - id: core-eu-1
      cluster_id: core-central-primary
      type: core
      external_ip: 203.0.113.10
      wireguard: { ip: 10.99.0.1, public_key: …, port: 51820 }
  ingress: { tls_bundles: […], sites: […] }
  service_registry: […]
  system_tenant_cluster_access:
    default_clusters: true
    platform_official_clusters: true

purser:
  cluster_pricing:
    - cluster_id: core-central-primary
      pricing_model: tier_inherit
      required_tier_level: 2

accounts:
  - kind: system_operator
    tenant: { ref: quartermaster.system_tenant }
    users:
      - email: ops@example.com
        role: owner
        password_ref: { flag: bootstrap-admin-password }
```

### With overlay — extra customer tenant + private cluster

```yaml
# gitops/clusters/media-central-primary/bootstrap.yaml
quartermaster:
  tenants:
    - alias: northwind
      name: Northwind Traders
      deployment_tier: regional

  clusters:
    - id: northwind-private-eu
      name: Northwind Private EU
      type: edge
      owner_tenant: { ref: quartermaster.tenants[northwind] }
      is_default: false
      is_platform_official: false
      mesh: { cidr: 10.99.16.0/20, listen_port: 51820 }

purser:
  cluster_pricing:
    - cluster_id: northwind-private-eu
      pricing_model: monthly
      base_price: "499.00"
      currency: USD
  customer_billing:
    - tenant: { ref: quartermaster.tenants[northwind] }
      model: prepaid
      tier: developer
      cluster_access: derived

accounts:
  - kind: customer
    tenant: { ref: quartermaster.tenants[northwind] }
    users:
      - email: admin@northwind.example
        role: owner
        password_ref: { sops: gitops/secrets/northwind.env, key: NORTHWIND_OWNER_PASSWORD }
```

The CLI merges the overlay onto the manifest-derived state. The final rendered file is
the union, with overlay-supplied tenants/clusters/pricing/accounts added and any
overlay-marked overrides applied to derived items.

## Service registry ownership and retirement

Set `registry_owner: <stable-deployment-name>` in a cluster manifest to make its
service registry authoritative. The CLI renders `quartermaster.registry_scope`
with that owner, the manifest's cluster IDs, and `complete: true`. Each instance
records `registration_source` and `registry_owner`. Reconciliation locks the owner
and atomically creates, updates, revives, and stops its registrations. Removed
instances retain their rows with `status=stopped`; the health poller and discovery
exclude them. The bootstrap dry-run prints the stopped instance IDs before
rolling back.

An omitted scope keeps additive reconciliation. `complete: false` permits scoped
upserts without retirement. Neither form stops runtime registrations, another
owner's instances, or rows in clusters outside the scope. Owner names must remain
stable across releases; changing one requires an explicit ownership migration.
Manifest loading rejects an owner reused by a sibling GitOps `cluster.yaml`
before reading encrypted host inventory. Separate GitOps repositories must also
choose distinct owner names when they share a Quartermaster database.

Existing instances start as `legacy`, while runtime registrations default to
`runtime`. A declared tuple can acquire manifest ownership when it is legacy or
an unowned manifest row. Runtime and other-owner rows refuse that takeover.
Retiring a legacy row absent from the new manifest requires reviewed adoption in
the bootstrap overlay. Its `registry_scope` repeats the exact derived owner,
clusters and completeness, and supplies `adopt` entries with `instance_id`,
`service_name`, `cluster_id`, `node_id`, `protocol`, and `port`. Every field must
match the persisted row; an opaque or deterministic ID alone establishes no
provenance. A mismatch aborts the transaction. Inspect the dry-run before the
normal apply. No migration guesses which historical instances to stop.
