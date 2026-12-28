# Node Enrollment - Provenance Model and GitOps Adoption

Every row in `quartermaster.infrastructure_nodes` carries an `enrollment_origin`
that records how the node joined and — critically — who owns its WireGuard private
key. This governs what the bootstrap reconciler may mutate, how audit treats the
node, and the adoption path that moves runtime-joined nodes under GitOps authority.

## The three origins

| Origin             | How the row was created                                             | WG private key custody                                                                        |
| ------------------ | ------------------------------------------------------------------- | --------------------------------------------------------------------------------------------- |
| `gitops_seed`      | Declared in `cluster.yaml`; inserted by the QM bootstrap reconciler | SOPS (`hosts.enc.yaml`); Ansible renders `/etc/privateer/wg.key`. Cold-boot capable.          |
| `runtime_enrolled` | Joined via a bootstrap token after the cluster was alive            | Generated and held on the node; the control plane only ever sees the public key               |
| `adopted_local`    | Runtime-enrolled node whose _public_ identity is now in GitOps      | Still on the node; Ansible preserves the on-disk key (`wireguard_private_key_managed: false`) |

`quartermaster.service_cluster_assignments.source` mirrors the same provenance idea
(`gitops_seed` | `runtime` | `adopted_local`) for logical service-to-cluster rows:
ordinary runtime upserts preserve the existing source; only explicit adopt/unmanage
operations flip it.

## Enrollment paths

**GitOps seed** — `cluster provision` renders the node into the bootstrap
desired-state file; the QM bootstrap reconciler inserts it with
`enrollment_origin = 'gitops_seed'` (`api_tenants/internal/bootstrap/nodes.go`).
Stable keys (`node_id`, `external_ip`, `wireguard.ip`, `wireguard.public_key`) fail
loud on drift; heartbeats, runtime status, and mesh-revision columns are owned by the
running node and never touched by bootstrap. Bootstrap may move a node between
clusters **only** when the row is `gitops_seed` or `adopted_local` — it refuses to
move `runtime_enrolled` rows it does not own.

**Runtime enrollment** — a node joins with a bootstrap token. Privateer's enroll flow
generates the WG keypair locally, persists a `pendingEnrollment` (0600) before the
RPC so a crash between server commit and local commit is replay-safe (the server's
replay branch, keyed on token + node_id + public_key, returns the already-assigned
identity without consuming a fresh token), and Quartermaster inserts the row with
`enrollment_origin = 'runtime_enrolled'`. The private key never leaves the node.
Privateer's managed sync loop also re-registers from local identity if QM loses the
row (`CreateNode` on `NotFound`) — the re-created row is again `runtime_enrolled`.

## Who can change a machine's identity

Every machine has the same `SERVICE_TOKEN`, so the token does not show which machine calls. The
private network does: a packet from a mesh address was encrypted with that machine's key.
`CreateNode` and `SyncMesh` therefore compare the address of the connection with the recorded
`wireguard_ip` (`api_tenants/internal/grpc/machine_identity.go`). Request metadata is not used.

- **A recorded machine.** Its mesh address, public key, port, external and internal address, name
  and type change only from its recorded mesh address. A registration that changes nothing is
  accepted from anywhere, because the agent repeats it.
- **A recorded machine without a mesh address** can record the address it is calling from. Its
  other fields do not change without that. The unique index on `wireguard_ip` keeps it from taking
  another machine's address.
- **A machine without a row** can claim a mesh address only by calling from it. The other machines
  accept that address only after an operator or an enrollment gave them its key. A machine that
  claims no mesh address is not part of the mesh and registers as before.
- **`SyncMesh`** answers only the recorded address.
- **A platform operator's login** is accepted from anywhere. `frameworks mesh wg record` uses it
  after it checked that every peer has the new identity.

Loopback never counts as a machine: every program on Quartermaster's own host and every SSH tunnel
arrives that way. The mesh has only IPv4 addresses; an IPv4 address on an IPv6 socket is compared
as IPv4.

A certificate token and an internal certificate follow the same address check (`tls.md`).

A refusal answers `FailedPrecondition` with the names of the fields. It is counted in
`quartermaster_machine_caller_refusals_total{operation,reason}` and logged with the node and the
caller's address.

An enrollment token can be bound to an address (`expected_ip`). A machine enrolls through Foghorn
(edges) or Bridge (infrastructure nodes), so these report the address they saw in `client_ip`, and
Quartermaster compares that. It reads `client_ip` only from a caller that presents the service
token; any other caller is compared by its own address. Pre-registration comes from Bridge or an
operator's CLI and does not compare the address, and for a bound token it returns no telemetry
credential: the machine receives that after it enrolled.

## Which services a machine can run

`infrastructure_nodes.platform_services` lists the platform services the operator's manifest runs
on the machine (`bootstrap-desired-state.md`, `machine_services`). With a list:

- `BootstrapService` registers a platform service only when it is on the list and the call comes
  from the machine's recorded mesh address, or with a platform operator's login. That also holds
  for a registration without a node ID whose address belongs to the machine.
- Navigator issues an internal certificate for a platform service only when it is on the list.

Services that are not FrameWorks platform services are not checked. Foghorn registers the
capabilities of edges (`edge-egress`, `edge-ingest`, `edge-storage`, `edge-processing`) that way.

An empty list refuses nothing. Machines enrolled with `frameworks mesh join`, installations without
a mesh and an older CLI have one. Quartermaster and Navigator count the calls they accepted without
a list in `quartermaster_machine_service_list_missing_total{service}` and
`navigator_machine_service_list_missing_total{service}`, and log the machine and service.

The list changes with `quartermaster bootstrap`, which `cluster provision` runs before it starts the
other services. A service that starts on a machine before that keeps asking and registers after it.
Refusals answer `FailedPrecondition` and are counted with operation `bootstrap_service` and reason
`unlisted_service` or `wrong_address`; Navigator counts them in
`navigator_internal_certificate_refusals_total{reason}`.

## Enrollment pause

An operator can pause new clusters and first-time machines with `frameworks admin enrollment pause`.
Nothing is paused by default. The pause is one row in `quartermaster.enrollment_pause`, with an
optional expiry; every change is kept in `enrollment_pause_audit`. Only the transactions that create
something new read it, so a connection, heartbeat or restart costs no lookup and takes effect with
the next creation on every replica:

- `CreateCluster`, `CreatePrivateCluster` and `EnableSelfHosting`, for every owner and for none;
- `BootstrapEdgeNode` and `BootstrapInfrastructureNode`, after they found no node with that ID;
- `CreateNode`, only for a node without a row, because mesh agents register again at every start.

A refused call answers `FailedPrecondition`. The only exemption is the Enterprise tier
(`tenants.deployment_tier`): the cluster's owner and the token's account must both be on it. The
suspension check runs first, so a suspended Enterprise account is refused with or without a pause.
Tokens can still be created, because re-provisioning an enrolled machine needs one. A machine is
known by its node ID, which an edge derives from its hostname, so an enrolled machine that returns
under another hostname counts as new. `quartermaster bootstrap` applies the operator's own GitOps
state and is not paused.

## Adoption: `mesh reconcile --write-gitops`

`frameworks mesh reconcile` implements the **Adopt-Without-Import** model: only the
node's public identity is written back to GitOps; private keys are never fetched from
the node.

1. Lists QM nodes with `enrollment_origin = runtime_enrolled` inside the manifest's
   clusters, partitioned into _pending_ (not in the manifest yet) and _in-progress_
   (manifest written by a prior run that failed before the origin flip — this makes
   reconcile idempotent across partial failures).
2. Without `--write-gitops` it only prints the plan. With it, pending hosts are
   written into `cluster.yaml` + `hosts.enc.yaml` using the same staged-then-committed
   flow as `mesh wg generate` (so the two files can't desync), with
   `wireguard_private_key_managed: false` telling Ansible to preserve the on-disk key.
3. Origins flip via the idempotent `SetNodeEnrollmentOrigin` RPC with
   `expected_current = "runtime_enrolled"` — a compare-and-set that refuses stale
   flips. Result: `runtime_enrolled → adopted_local`.

## Promotion: taking key custody

Full GitOps key authority (`adopted_local → gitops_seed`) is a deliberate two-step:

1. `frameworks mesh wg rotate <host>` writes a new SOPS-managed key and clears the
   preserve-key markers; `cluster provision` renders the new `/etc/privateer/wg.key`
   and Privateer SyncMesh's the new public key back to QM.
2. `frameworks mesh wg promote <host>` verifies QM's recorded public key matches the
   manifest (i.e. the node actually adopted the rotated key) and only then flips the
   origin. Promote is deliberately separate from rotate: flipping at rotate time
   would claim GitOps authority before the running node converged. If QM's key
   hasn't converged, promote fails with a retry-after-SyncMesh message.

## Legacy keyless fingerprint recovery

Fingerprint lookup is identification, not key enrollment. A keyless or
malformed stored key always returns `FailedPrecondition` with
`enrollment_token_required`; there is no compatibility mode that treats a
request-supplied key as authority.

The `quartermaster_node_identity_keys_v0_3_0` data migration is a read-only
census and release gate for active `gitops_seed` and `adopted_local` nodes,
which are the nodes the platform operator can remediate. A `runtime_enrolled`
self-hosted node does not block the platform release; the strict runtime
identity check still applies when that node connects, so it must re-enroll
before it can rejoin. Before the strict binary is installed, operators run
the equivalent `SELECT` from the self-hosted edge rollout runbook directly
against the existing Postgres service; that pre-deploy census does not depend
on the replacement Quartermaster binary or an adoption marker. Inventory
affected node IDs, schedule their brief disconnect, and block postdeploy until
each one has been recovered. Operators recover an edge node by issuing a fresh
`edge_node` token for its existing tenant and cluster, preserving its hostname
and stable fingerprint, and reconnecting once with
`HELMSMAN_ROTATE_NODE_IDENTITY=true`. `BootstrapEdgeNode` locks and validates
the token and existing binding, rotates the key, consumes token usage, and
commits those changes atomically. When Foghorn returns the first accepted
`ConfigSeed`, Helmsman persists a non-secret enrollment receipt and stops
sending the consumed token on reconnects. Rotation completion is persisted
before cleanup is requested. Native installs scrub the managed enrollment file
and `HELMSMAN_ROTATE_NODE_IDENTITY` directly. The edge container instead asks a
narrow root helper to scrub the root-owned bind mounts, so the non-root
Helmsman process never needs host-file ownership changes. Cleanup retries until
both value-only rewrites and the request removal are durable; neither rewrite
truncates its surrounding environment file. The helper has no feature knob: it
runs in every managed edge container, accepts only the fixed `/data/state`,
`/run/frameworks/.edge-enroll.env`, and `/run/frameworks/.edge.env` paths,
walks enrollment state through no-follow directory descriptors, refuses
symlinks and non-regular targets, verifies that the request and node receipt
belong to Helmsman's runtime UID, and rejects credential files owned by that
UID. Repeated attempts for the same accepted enrollment retain the
request's original age. A later accepted rotation atomically replaces an
obsolete request so stale native or interrupted cleanup state cannot block the
new credential generation. Helmsman exports pending/age/outcome metrics plus a distinct
observation-error gauge. Platform alerts distinguish a readable request that is
not draining from cleanup state that cannot be safely read or trusted. Once a
pending request has been observed, a disappearing state mount is an observation
failure and retains the last known pending age. The managed container also treats
a missing state directory as an observation failure after a process restart in
both container and native modes, because completion cannot be proven without
the configured state mount. A direct scrub
failure is returned to the control loop as expected pending cleanup and logged at
warning level with its underlying filesystem/configuration cause after the
durable retry request is created. Supplying
an enrollment credential without both managed credential-file paths creates
visible, retryable cleanup work instead of reporting a successful no-op. The
request is a cleanup trigger, not an authentication
proof: a compromised Helmsman can already withhold registration and sees the
same token in its process environment. The helper therefore grants it no wider
root capability—its only possible mutation is blanking those two fixed fields
after the node-specific local acceptance receipt exists. A fresh explicit
rotation still uses its fresh token. Operators should verify the managed token
file is empty after a successful reconnect; unmanaged deployments must remove
the bearer secret themselves.

Accepting a rotation refuses the previous key at once. Quartermaster rejects a
registration that proves it, and Foghorn marks it refused for the whole control
cell before it admits the new key. Open connections that proved the previous key
end within seconds, and each ConfigSeed is checked against the node's current
identity before it is sent, so they receive no further certificates.

During a Quartermaster outage, Foghorn may restore only a previously persisted,
unexpired admission whose stable fingerprint digest and Ed25519 public key both
match; a stale configured enrollment token does not disable that local recovery.
An ambiguous fingerprint blocks the current authority lookup but is not a
revocation signal: Foghorn preserves the existing local pin without using it
while Quartermaster is reachable, so cloned-image ambiguity cannot erase an
otherwise valid outage fallback.
The release gate clears once the census reports zero.

Never repair this condition with a direct database update or by deleting the
fingerprint. A replacement host whose stable fingerprint does not match needs a
new enrollment identity; knowing the old node ID or observed IP is insufficient.

`frameworks mesh wg audit` cross-checks manifest identity, QM state, and each
agent's reported `applied_mesh_revision` (see `privateer-mesh.md`).

## Node whose keys may be exposed

A node holds its identity key and the private keys of every certificate its
cluster serves. When someone else may have read them, work in this order:

1. Close the way the keys were read.
2. Rotate the node identity. Until then, whoever holds the old identity key can
   register as the node and receive the replacement certificates.
3. Replace the certificates the node received with
   `frameworks admin certificates replace`.
4. Wait until `frameworks admin certificates status` shows the new key on every
   endpoint, then revoke the old certificates with
   `frameworks admin certificates revoke`.

A running native Linux edge needs only a Helmsman restart for step 2. MistServer
and Caddy keep running, so sessions continue without a drain or reinstall; new
viewers and publishers are refused for the seconds Helmsman is down. Issue a token for
the node's own cluster and tenant with `frameworks admin clusters enrollment-token`,
then on the node:

```bash
sudo install -o frameworks -g frameworks -m 0600 /dev/stdin /etc/frameworks/helmsman-enroll.env <<< "EDGE_ENROLLMENT_TOKEN=<fresh-token>"
sudo sed -i 's/^HELMSMAN_ROTATE_NODE_IDENTITY=.*/HELMSMAN_ROTATE_NODE_IDENTITY=true/' /etc/frameworks/helmsman.env
sudo systemctl restart frameworks-helmsman
```

Helmsman empties the token and clears the flag once Foghorn has accepted the new
key. `frameworks edge provision --force-reenroll` also rotates the identity, but
it puts the bootstrap Caddyfile back as well, so HTTPS on the node fails until
the next ConfigSeed is applied. Use it for a node that lost its state.

## Key Files

- `pkg/database/sql/schema/quartermaster.sql` - `enrollment_origin` column + provenance comments
- `api_tenants/internal/bootstrap/nodes.go` - GitOps-side reconciler and ownership rules
- `api_tenants/internal/grpc/server.go` - runtime `CreateNode` (token path), `SetNodeEnrollmentOrigin`
- `api_mesh/cmd/privateer/enroll.go` - replay-safe runtime enrollment substrate
- `cli/cmd/mesh_reconcile.go` - adoption (`--write-gitops`)
- `cli/cmd/mesh_wg_promote.go` - convergence-checked promotion
- `cli/internal/mesh/manifest.go` - staged GitOps file writes

## Gotchas

- `adopted_local` looks GitOps-managed in the manifest but the key is still
  node-local: losing the host loses the key, and a re-provision cannot cold-boot the
  mesh identity until `wg rotate` + `promote` complete the promotion.
- Bootstrap treats `runtime_enrolled` rows as read-only for placement: a
  `cluster_id` mismatch against the manifest is an error, not a move.
- `SERVICE_TOKEN` delivery differs by origin: Ansible for seed nodes, `mesh join`
  for runtime-enrolled ones — enrollment state on disk carries no bearer
  credentials.
- A legacy keyless edge is offline after the strict Quartermaster rollout until
  token-authorized recovery completes. Plan that interruption from the census;
  the release gate prevents silently carrying a keyless active row forward.
