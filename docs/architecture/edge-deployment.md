# Edge Deployment - Cross-Platform Edge Node Provisioning

The edge stack (Helmsman, MistServer, Caddy) supports Linux and macOS in two modes: **container** (the single `frameworks-edge` image, all three services under s6-overlay in one container) and **native** (systemd on Linux, launchd on macOS). `docker` is accepted as a deprecated alias for container; the old 3-container compose stack is gone. The CLI detects the target OS/arch over SSH and uses the appropriate service manager and filesystem layout.

## Architecture

```
frameworks edge deploy --ssh admin@target --mode container
    │
    ├─ Bridge creates or resolves the edge cluster + enrollment token
    ├─ Bridge validates bootstrap state through Quartermaster
    ├─ PreRegisterEdge resolves node ID, edge domain, pool domain, Foghorn address
    ├─ SSH connect, detect OS/arch
    │   ├─ container → single edge image (linux: host networking; darwin: published ports)
    │   ├─ Linux + native → systemd path
    │   └─ Darwin + native → launchd path
    │
    ├─ Preflight checks (OS-aware)
    ├─ Install compose file + env (container) or pinned native binaries (native)
    ├─ Write config, internal CA, certs, and service definitions
    ├─ Start services
    └─ Helmsman enrolls with Foghorn through the control stream
```

## Container Mode (single edge image)

One image — `livepeerframeworks/frameworks-edge` (also on GHCR) — runs the whole stack under **s6-overlay v3** as PID 1: `init-seed` (oneshot) → `caddy` + `mistserver` → `helmsman`. Sources live in `edge/` (Dockerfile, s6 service tree, `stage-dist.sh`).

- **Same artifacts as native.** The image is debian-based and ships the pinned **native release tarballs** (glibc) staged by `edge/stage-dist.sh`. Foghorn-driven in-place updates (`DesiredStateUpdate`) therefore download byte-identical artifacts inside the container; `DEPLOY_MODE=container` nodes are fully eligible for automatic release convergence.
- **Persistent volumes**: `frameworks_opt:/opt/frameworks` (binaries; updates survive recreate), `frameworks_etc:/etc/frameworks` (certs/pki/mist config/version files), `caddy_etc:/etc/caddy` (activated Caddyfile), `caddy_data:/var/lib/caddy`, `edge_storage:/data/storage` (reclaimable hot media), and `edge_state:/data/state` (ConfigSeed, trigger WAL, fences, node identity, processing overrides). Remote Ansible installs use stable `./storage` and `./state` host binds for the last two. Host binds also include `./pki` (initial CA) and `./telemetry`.
- **Seed semantics** (`helmsman seed-edge`, `api_sidecar/internal/edgeseed`): installs image-baked components onto the volume when missing, and upgrades only versions a previous image seeded (tracked in `/etc/frameworks/image-seeded-versions.env`). A Foghorn-pushed version — newer or deliberately pinned older — is never touched; the release reconciler stays the source of truth.
- **Mist API account**: MistController (FrameWorks Mist v0.3.22 and later) takes its API account from `MIST_API_USERNAME` (default `frameworks`) and `MIST_API_PASSWORD` in its environment, stores it like `-a user:password` (`account.<user>.password`, the MD5 digest; a changed password replaces the stored digest at the next start), and removes both variables from its environment before it starts any input, output or process. The password therefore never reaches a command line, where the process list would show it. Every path supplies the variables from an owner-only file: the container from `.edge-secrets.env` plus `MIST_API_USERNAME` in the compose environment (kept for s6 services by `S6_KEEP_ENV=1`), systemd through the unit's `EnvironmentFile`, and macOS through the launchd wrapper, which exports the 0600 env file before `exec`. An explicit `-a` takes precedence over the environment. The container's Mist service refuses to start with an empty `MIST_API_PASSWORD`, since Mist would otherwise run without an account while Helmsman cannot log in. The dev Mist configs (`infrastructure/mistserver.conf`, `infrastructure/two-cell/mistserver-b.conf`) carry no account, so dev and stack edges take the same path: the dev `.env` supplies `MIST_API_PASSWORD`, and `scripts/stack/up.sh` generates one per slot.
- **Runtime config recovery**: the image/native seed is bootstrap material, not
  the ongoing Mist authority. Helmsman applies the last-good ConfigSeed from
  local persistence immediately and then reconciles with Foghorn. Operators do
  not hand-edit Mist trigger configuration; a stack restart converges it from
  code. Foghorn can rebuild ConfigSeed from its durable last complete record
  while central services are unavailable.
- **Process control**: the updater's `ServiceController` seam (`api_sidecar/internal/updater/procctl*.go`) selects systemd/launchd/s6 via `HELMSMAN_SUPERVISOR` or auto-detection. Under s6: Caddy restart = admin-API `/stop` + s6 relaunch (ambient `CAP_NET_BIND_SERVICE` re-granted by the run script via `setpriv`); Mist reload = direct same-uid `SIGUSR1`; helmsman self-update replaces the program inside the running process under every supervisor (`api_sidecar/cmd/helmsman/listener_handoff.go`). Helmsman first answers the connections it has already accepted: requests get one second to finish, and MistServer's triggers three, because it sends an asynchronous trigger only once. The listening sockets stay open meanwhile, so MistServer's trigger connections wait in the kernel queue until the new program accepts them. The process ID does not change. Helmsman exits with status 0 instead, and the supervisor relaunches it, when the installed program is too old to take over the sockets or cannot be started, or when `/etc/frameworks/helmsman.env` changed since the process started; an updated program that crashes is also relaunched by the supervisor.
- **Users**: native parity — `frameworks` (1001) runs helmsman + Mist, `caddy` runs the proxy. The account is not in the `caddy` group: helmsman's run script adds that group (`setpriv --groups caddy`) for the 0640 cert/key contract and the admin socket `unix//run/caddy/admin.sock|0660`, so Mist and everything it starts run without it. The container has no per-process file system view, so Mist can still write what the account owns there; see [Process isolation](#process-isolation).
- **Networking**:
  - Linux: `network_mode: host`. Media UDP at native speed, loopback semantics, and the host `node_tuning` sysctls (rmem/wmem max, BBR, somaxconn) apply directly to container traffic.
  - macOS (Docker Desktop/OrbStack): bridge with the bounded published port set — 80, 443, 1935 (RTMP), 4200 (DTSC), 5554 (RTSP), 8080 (HTTP), 8889/udp (SRT), 18203/udp (WebRTC). Mist pins WebRTC and SRT to those single UDP ports in `managedProtocolDefinitions`. Docker Desktop's host networking is deliberately NOT used (broken UDP semantics on macOS). A privileged `edge-tuning` oneshot applies the non-namespaced media sysctls inside the Docker Linux VM on every `compose up`.
- **Thumbnails** need no plumbing (same-container `/tmp/mist_thumbs`); hot-storage cleanup/eviction behaves exactly as native given the dedicated `edge_storage` volume — on macOS set `HELMSMAN_STORAGE_CAPACITY_BYTES` so thresholds track a real budget instead of the whole Docker VM disk.
- **Volumes should be local filesystems**: Mist payload entries are promoted with same-directory atomic renames, while hot storage depends on timely and accurate capacity reporting. On macOS prefer named volumes over virtiofs binds for media I/O performance.

### Development stack

The dev `docker-compose.yml` runs the same image as its `edge` service (profile `edge`, on by default in the generated `.env`), built locally as `frameworks-edge:dev`; the `two-cell` profile adds `edge-b` for the second cell. There is no separate Helmsman or MistServer dev container.

- **Staging.** `make edge-dev-dist` (`scripts/edge-dev-dist.sh`) runs `edge/stage-dist.sh` with Helmsman built from the working tree, the latest published MistServer release (resolved by `scripts/resolve-mist-release.sh`, the same script the release workflow uses to pick the Mist a platform release bakes), and the Caddy artifact pinned in `config/infrastructure.yaml`, all checksum-verified. `EDGE_DEV_MIST_TAR` swaps in a local MistServer install tree; `scripts/verify-mist-current-source.sh` writes one from a Mist checkout when `MIST_INSTALL_TREE_OUT` is set. Each run stamps Helmsman (and a local Mist tree) with a unique version, so `seed-edge` replaces the copies on the `edge_opt` volume after `docker compose up --build edge`.
- **Shape.** Bridge networking with the Mist ports published on the host (4242, 8080, 1935, 5554, 4200, 8889/udp, 18203/udp); Caddy's 80/443 and Helmsman's 18007 stay container-internal, and the dev nginx on 18090 routes `/view/`, `/hls/`, `/webrtc/` and `/mist/` to `edge`. `EDGE_DOMAIN=localhost`; the node enrolls with the demo bootstrap token. Compose overrides `MISTSERVER_URL`, `MISTSERVER_HTTP_URL` and `HELMSMAN_WEBHOOK_URL` to loopback because the shared `.env` names compose services.
- **Mounts.** `infrastructure/mistserver.conf` is mounted read-only at `/etc/frameworks/mistserver.seed.conf` (its triggers point at `localhost:18007`; Helmsman reconciles them through the Mist API). When the `edge_etc` volume has no `/etc/frameworks/mistserver.conf`, `seed-edge` creates it from that seed (owner-only, controller listener set) before Mist starts, and an existing runtime config is never replaced from the seed, so Mist's saves stay in the volume; `docker compose down -v` reseeds. The two-cell `edge-b` mounts `infrastructure/two-cell/mistserver-b.conf` the same way. `infrastructure/demo-recordings` is mounted at `infrastructure/demo-recordings` at `/data/storage`. The recordings bind is a dev convenience over the local-filesystem rule above; the other paths use named volumes.

`frameworks edge deploy` is the operator-friendly path. It can either use the logged-in Bridge flow to create/reuse an edge cluster and issue an enrollment token, or accept a pre-existing `--enrollment-token`. `frameworks edge provision` remains the lower-level/admin path for explicit domains, manifests, registration, and certificate fetches.

## Cluster Node Lifecycle

`frameworks cluster nodes ...` is the platform-operator lifecycle surface for edge nodes registered in the FrameWorks control plane:

```
frameworks cluster nodes add --ssh ubuntu@edge-1
frameworks cluster nodes list
frameworks cluster nodes drain --node edge-1
frameworks cluster nodes resume --node edge-1
frameworks cluster nodes remove --node edge-1 --wait 4h
frameworks cluster nodes evict --node edge-1
```

`cluster nodes add` always targets an existing platform-managed cluster. It defaults to the active context `cluster_id`, prompts for a cluster on TTYs when the context has no default, mints a short-lived enrollment token through Quartermaster, and passes that token directly into the existing edge deployment pipeline without printing it. Platform/provider contexts mint with GitOps-backed service auth and the system tenant. Quartermaster requires provider authority to mint node enrollment tokens; ordinary tenant subscriptions can inspect and use cluster capacity but cannot add infrastructure. Lifecycle-managed adds default to native mode and, unless `--version` is supplied, install from the cluster's release target. Clusters without a release target use the stable manifest. Container mode is a first-class install mode with the same release-target convergence: the single edge image applies in-place component updates exactly like native nodes. This keeps token handling internal while reusing the established Bridge bootstrap, Quartermaster, Foghorn, and Ansible role path.

Before provisioning, `add` probes the target over SSH. New installs write a `CLUSTER_ID` marker into the edge environment; subsequent runs use that marker to distinguish a clean target, a complete same-cluster install, a foreign cluster, and an existing edge install without a cluster marker. A same-cluster target only short-circuits when the edge stack and node marker are present, Quartermaster still has an active node registration, and Foghorn reports live node health. Partial installs, stale markers, missing registrations, non-active registry status, and unmarked installs require `--force-reapply` after operator confirmation. Foreign clusters are refused.

If an enrolled node loses its durable Helmsman state, recover it with a fresh
enrollment token and `frameworks edge provision --ssh <user>@<host>
--force-reenroll --enrollment-token <fresh-token>` (or `--local`). That explicit
flow authorizes a node-key rotation while retaining the tenant/node and stable
machine/MAC binding. The fresh token identifies that one rotation across
retries; once Foghorn accepts it, restarts with the same provisioned request
reuse the accepted key. Normal redeploys never rotate the identity. Do not delete
Quartermaster rows or edit the Mist config by hand.

Node-targeted commands accept `--node <name-or-id>` and use an interactive node picker on TTYs when no selector is provided. `--node-id` remains as a deprecated scripting alias.

`drain` sets the node to `draining`, which stops new placement while allowing existing sessions to finish. `resume` returns the node to `normal`. `remove` is graceful by default: it sets `draining`, waits up to 4 hours for active streams to reach zero unless `--wait` changes the deadline, then marks the Quartermaster registry row `retired` and sets `maintenance`. `remove --wait 0` is rejected; use `evict` for immediate fencing. `evict` marks the registry row `evicted` at once and then sets `maintenance`. Mesh and DNS eligibility already filter to active nodes, so these non-active statuses remove the node from normal routing surfaces without deleting historical identity data.

The registry status is the authority, so both commands also work for a node that is not connected: they print which step was skipped and why. If Foghorn cannot be reached, `evict` still writes the registry status and then returns an error. `remove` stops before it changes the registry, because it cannot tell whether streams are active. Both can be run again to finish. `drain` and `resume` refuse a `retired` or `evicted` node. To select a node of a disabled cluster, use its node ID.

### Evicted and retired nodes

`retired` and `evicted` are terminal. Only a platform operator or a service can change them; a cluster owner can retire or evict a node of an active cluster, but cannot replace one terminal status with the other. Quartermaster writes the status and takes all of the node's service instances offline in one transaction. After that:

- Health reports, health polls, mesh heartbeats, manifest reconciles and disabling or enabling the cluster do not change the status or start an instance. `BootstrapService` refuses a service on the node.
- Enrollment refuses the node ID, machine ID, MAC digest, identity key and WireGuard key of the node, also under another node ID.
- Navigator does not issue or renew internal certificates for the node.
- Every Foghorn replica asks Quartermaster every 30 seconds which of the nodes it holds are terminal (`ListTerminalNodes`). It deletes their saved admissions and closes their control streams in the whole cell, so an evicted node cannot use a saved admission during a Quartermaster outage. If the lookup fails, nothing changes.

The fingerprint binding stays as evidence and is what recognizes the machine later. Unbinding it does not revoke anything and does not reactivate the node, but it removes the recorded machine ID, MAC digest and identity key. The same machine can then enroll under another node ID with a valid token.

## Personas

The CLI shape is shared across operator personas, but the auth path is different:

| Persona    | Typical scope                                                            | Node lifecycle auth path                                                           |
| ---------- | ------------------------------------------------------------------------ | ---------------------------------------------------------------------------------- |
| platform   | Provider/operator access to platform-official clusters and core services | GitOps-backed service token; lifecycle RPCs intentionally omit user JWT metadata   |
| selfhosted | Tenant-owned BYO edge footprint                                          | Edge deploy goes through Bridge; no direct Quartermaster/Foghorn lifecycle surface |
| user       | Account, billing, insights, Skipper interactions                         | Public Bridge/account APIs; no cluster node lifecycle mutation                     |

Self-hosted is not a separate node type from edge. It is the tenant-owned operator persona for a BYO edge footprint. The operator does not run Quartermaster or Foghorn in this flow. Bridge creates or reuses the private edge cluster, mints the enrollment token, validates bootstrap state through Quartermaster, and may proxy only Foghorn's public `PreRegisterEdge` bootstrap RPC. Those edges are still managed by the platform control plane. `frameworks cluster nodes ...` is a platform/operator surface for direct Quartermaster/Foghorn lifecycle operations, not the BYO edge path. Hosted user contexts remain separate: they can inspect account and cluster insights through public account APIs, but they cannot drain, remove, evict, or add infrastructure nodes.

Production service environments are rendered by the CLI's service renderer,
not copied from the development `docker-compose.yml`. Commodore receives the
media-authority signer and public recipient map; each Foghorn receives the trust
set, explicit control-cell ID, and only its own cell decryption key; Helmsman
receives neither. The seal root is derivation input and is removed from every
workload environment. Production rendering fails rather than starting a
partially configured authority plane when any required signer, recipient,
cell-ID, trust, or seal input is absent. The recipient key ID binds the
control-cell ID and public key and is recomputed by Commodore and Foghorn at
startup, so cross-cell key placement is rejected before media serving begins.

## Edge Release State

Quartermaster owns the release catalog and cluster target:

- `quartermaster.edge_releases` stores release-track/version rows with the per-component release manifest. Valid tracks are `stable`, `candidate`, and legacy `rc`; `edge` is the component family, not a track.
- `quartermaster.cluster_release_targets` stores the target track/version, pause/resume state, and operational rollout plan for each cluster. Quartermaster creates an unpaused `stable` follower in the same transaction as a new self-hosted edge cluster. The v0.3.18 migration fills missing targets for older clusters. Existing rows stay authoritative, including operator pauses, pins, channels, and rollout plans. Foghorn reads these rows and reconciles connected edges; an offline edge catches up when it reconnects.

Foghorn owns runtime state:

- `foghorn.node_components` stores component versions reported by Helmsman in `NodeLifecycleUpdate`.
- `foghorn.node_update_state` stores the latest node update phase and error state, and the attempt it follows: its ID, whether it included Mist, its cluster, and a row version every save raises.
- `foghorn.node_update_results` stores every update result a node delivered, saved before Foghorn acknowledges it, also one that matched no saved update.
- `foghorn.node_mist_sends` records each Mist package sent to a node, in the transaction that saves the start of its update.

Only the replica that holds a node's control connection starts and sends the node's updates; no update is ever relayed between replicas, because a relayed update can reach Helmsman after a newer one. A replica refuses an update relayed to it by an older replica, which then records that update as failed. Each update carries an attempt ID as `ControlMessage.request_id`, which Helmsman echoes on its result; a result ends only the attempt whose ID it echoes, so a late result of an earlier attempt never ends a later one. A result without an ID ends only an update an older replica saved without one, matched by release and components. Each control stream opens with `ControlCapabilities.update_connection_id`, and every update sent on it carries that ID in `DesiredStateUpdate.connection_id`. On a stream that announced an ID, Helmsman refuses an update without an attempt ID or with another stream's ID; on a stream from an older Foghorn it checks nothing. New updates start only while every live replica heartbeats `foghorn.control_replicas.update_feature_level` 5 or higher: an older replica relays updates without IDs, saves updates without IDs, acknowledges results without saving them, writes node modes without a version, completes a Mist warm-up without the package proof, or cannot end the warm-up of an edge whose address it may not connect to. Updates already sent still end. A failed attempt that included Mist, or one an older replica started, keeps Mist from being sent to that node again by itself at the same target; one that sent only Helmsman or Caddy does not. The exception is a Mist failure whose result carries `ComponentApplyResult.proven_unchanged`: Helmsman sets it when the component failed before any installed file changed or any process was signalled (a refused cordon token, a missing field, a failed download or checksum, a refused Mist login, a Mist update waiting for a Helmsman restart, or an update that ended before its install began). Foghorn counts these failures per node, package and target in `foghorn.node_mist_sends.unchanged_count` and sends Mist again by itself 1, 2, 4 and 8 minutes after the first four, and never after the fifth; a send at another target starts the count again. A Helmsman older than v0.3.18 never sets the field, so its Mist failures are not retried. `frameworks cluster edges rollout retry` returns one named failed attempt to idle; for an attempt that may have included Mist, only 20 minutes after its result deadline. Rollout slots are counted from the cluster's saved open updates, also of an edge this Foghorn no longer tracks. `GetClusterUpdateCompletion` is the done proof: for every edge the caller names, Foghorn answers from its saved update rows and saved component versions alone whether the edge is done, has an update open (any phase other than idle or failed, of any target), failed at the target, is behind, or has nothing saved. It is computed on each call; no finished release is recorded. `frameworks cluster edges rollout status` reports a cluster converged only when every edge reports the target versions and the done proof agrees; against a Foghorn without the proof, the versions decide. While a cluster's control moves to another cell (`ClusterReleaseTarget.control_cell_switching`), no Foghorn starts an edge update for it, and `frameworks admin clusters reassign-control-cell` refuses to move a cluster whose current cell has one open; see [Control-cell reassignment](foghorn-ha.md#control-cell-reassignment).

Helmsman keeps every update result in its durable control outbox until Foghorn acknowledges it. When the outbox folder cannot be prepared (a full or read-only state disk), Helmsman reads Foghorn's first message: if it announced `ControlCapabilities.starts_no_update_without_result_queue`, Helmsman registers with `Register.update_results_unusable`, and the replica holding that connection starts no edge update on the node; a Mist drain already under way ends before its send, and the node returns to service, idle with the reason, because a lost result would leave the attempt unknown and keep Mist from the node until an operator retry; with an older Foghorn, or one that sends nothing first within 10 seconds, it does not register, as before. The flag lasts for the connection; Helmsman clears it when it next registers with a usable outbox.

A Helmsman update whose result arrived waits up to two minutes for the new Helmsman to connect. When the node is still connected, 30 seconds after the result was saved, on a stream registered before it, the process that installed the update has not restarted; the replica holding that stream sends `HelmsmanRestartRequest` with the installed version. Helmsman restarts only when that process installed that version and does not run it yet, and stores any other result waiting in memory first. A Helmsman older than v0.3.18 ignores the request, so it helps from the first Helmsman update that a v0.3.18 or later Helmsman installs.

Every node mode write raises `foghorn.node_maintenance.mode_version`, and memory and Redis take a mode only with a higher version, so a late write never replaces a newer mode. The update flow writes a mode only over the version it read and only over a mode it set itself or the normal mode, so an operator's mode stays.

Helmsman reports installed component versions on every lifecycle update. Initial native installs pass Helmsman, MistServer, Caddy, and config-schema versions into the Helmsman environment from the same GitOps manifest that supplied the artifact pins; after an agent-pull update, Helmsman records the applied component version in `/etc/frameworks/component-versions.env` (or the platform-equivalent config directory). Foghorn persists those versions and includes them in node health, so `frameworks cluster nodes list --health` can show component versions next to mode and stream counts.

The Helmsman control stream also carries `DesiredStateUpdate` and `UpdateApplyResult`. Helmsman downloads and checksum-verifies requested artifacts, applies them to the native install path, restarts/reloads the affected component, records the installed version, and rejects drain-required updates unless Foghorn supplied a non-expired cordon token. Foghorn persists component-level results and rejects apply results whose `target_release` no longer matches the node's persisted update target. Successful Mist updates move through `warming`; only after the node reports the expected component versions, sends a fresh healthy lifecycle heartbeat, and passes the edge endpoint probe (see [Addresses between media nodes](federation.md#addresses-between-media-nodes)) does Foghorn return it to `normal` mode and mark the update phase `idle`. Failed results mark the node `failed` and leave it fenced for operator inspection.

An update leaves the same records beside the installed files as `edge provision`: the `.installed-*` marker of the package, MistServer's `manifest.json` and Helmsman's `.binary-sha256`. To a node that runs its whole target release, Foghorn sends `InstalledPackages` once per connection. For each package whose marker is the only one in its install directory, Helmsman then writes a missing or different record, under the install lock, without installing, restarting or reloading anything. It leaves `.binary-sha256` alone when the program changed after its marker was written, so `edge provision` still finds a changed program and installs the release's one.

Every MistServer release package carries `share/mistserver/SHA256SUMS`, one `<sha256>  <path>` line per installed file, links listed with the hash of their target (see the MistServer README, "Package file list"). Helmsman checks the installed MistServer against that list at start, after every Mist install (also one skipped because the package already runs) and on Foghorn's `MistPackageProofRequest`. Each check waits for the install lock, so it never reads a package half replaced, and gives a `MistPackageProof`: `verified`, `mismatch` (a listed file missing or with another hash), `no_list` (a package from before the list), or `unreadable` (the list is malformed, names a path outside the install root, or a file cannot be read), with the files checked, up to ten failures, the installed version and the attempt or request ID it answers. A successful Mist component result carries the check made right after its install, with the update's attempt ID, and every node report carries the newest check. Helmsman registers with `Register.mist_package_proof`; for such a node Foghorn completes a Mist warm-up only when the node's newest check answers this update's attempt and is `verified` or `no_list`. Any other state fails the warm-up with the failed files as the last error. When no check of the attempt has arrived 20 seconds into the warm-up, for example after a Helmsman restart, the replica holding the connection asks for one, at most every 20 seconds. A Helmsman before v0.3.18 registers without the flag, and its warm-up is decided as before. The capability and the newest check live in node state with the time they arrived, so a node snapshot from an older replica never erases them. `frameworks cluster edges rollout status` shows the newest check of each edge and reports an edge whose check is `mismatch` or `unreadable` as failed.

Foghorn never connects to an address the node relay guard refuses: a private address of an edge whose cluster has another owner than Foghorn's, unless both clusters are platform-official. A customer's edge whose domain resolves to its own LAN gets such a refusal on the warm-up probe. Helmsman then checks the endpoint on its own box: on Foghorn's `LocalWarmupCheckRequest`, which carries the update's attempt ID and release, it sends the request the probe would have sent, to the base URL it reports, to that URL's port on 127.0.0.1 (then ::1) with the URL's host name for the `Host` header and TLS server name, never following a redirect. The check passes on the probe's rule: an answer below HTTP 500 that is no redirect, within 3 seconds. Helmsman keeps the newest check, and every node report carries it as `NodeLifecycleUpdate.local_warmup_check`. Helmsman registers with `Register.local_warmup_check`; for such a node, when the probe is refused, the replica holding the connection asks for a check at most every 10 seconds, and the warm-up ends only on a passing check that answers this attempt and release and arrived after the warm-up began. A failing check keeps the warm-up waiting, and its deadline failure names the refused probe and the check's reason. A Helmsman without the flag, or an attempt saved without an ID, keeps the refused probe, so its warm-up fails at the deadline naming `address not allowed`. The capability and the newest check live in node state with the time they arrived, as the package proof does. An edge whose address Foghorn may connect to keeps Foghorn's own probe.

Foghorn runs an edge release reconciler against Quartermaster's `cluster_release_targets`. It resolves the target release row, diffs **per-component** desired versions against `foghorn.node_components`, and pushes direct Helmsman/Caddy updates over the existing Helmsman stream. The diff is per-component, not row-level: a new release whose row-level `EdgeRelease.Version` advances but whose per-component `service_version` strings are unchanged (because those components carried forward — see `docs/architecture/build-and-packaging.md`) does not roll any edge node.

That in-band update path exists only after Helmsman has passed Foghorn's minimum
control-protocol check. An edge below the minimum is rejected before its control
connection is published, so it cannot receive an updater command over that
connection. Any release that raises the minimum without a mixed-version window
must require operators to redeploy affected edges out of band and must describe
the resulting routing interruption in its upgrade notes.

### Helmsman and MistServer update order

Foghorn sends a newer Helmsman before any other component. It sends MistServer
only over a connection that registered with `Register.mist_request_login`, which
means that the running Helmsman process logs in with every MistServer API
request. An absent field counts as false. The value exists only on that
connection. Reported component versions cannot replace it, because Helmsman
records its new version before it restarts.

Only the Foghorn replica that owns the node's current connection can allow a
MistServer update. It checks before it starts a drain or records an update, and
again on the sending connection while holding that connection's send gate. If
the node reconnects in between, nothing is sent. Like every update, a
MistServer update is never relayed. Every replica runs the reconciler, so the
owning replica sends it. A replica that cannot confirm ownership leaves the
MistServer update, any drain and every other component to the owner.

While MistServer is held, Helmsman and Caddy still update, and the node stays
in service and does not use rollout budget. Foghorn logs a warning when the
replica with the connection refuses. Once nothing else is left to send, the
owner also records the reason in the node's update state as `idle`, which
`frameworks cluster edges rollout status` shows as `last_error`. An earlier
`failed` state keeps its own reason, and so does a missing build for the node's
platform. MistServer follows on a later pass, after a Helmsman that reports the
capability connects. If the node already reports the target Helmsman version,
Foghorn does not send Helmsman again; the new process must start, for example
after a Helmsman restart.

When a release contains an older Helmsman, the order is reversed. A connected
Helmsman with the capability first applies the release's MistServer, and is
replaced only once the node reports that MistServer version. If the release has
no MistServer, or has no build for the node, Helmsman is held. A connected
Helmsman without the capability can be replaced straight away. This order
applies only to release tags such as `v1.2.3` or `v1.2.3-rc1`; any other version
is treated as newer. It also assumes that each release pairs a Helmsman and a
MistServer that work together. `rollback_disabled` in the release catalog only
stops the automatic rollback of a failed `cluster upgrade`. It does not stop an
edge release target from moving to an older release.

These checks need every Foghorn replica of the cell to run a release that has
them. A replica without them can send MistServer to any connection it holds. If
it relays an update to a replica with the checks, that replica refuses it and
the sender records the update as `failed`. `cluster release apply` and
`cluster upgrade --all` set the edge release target only after every service
upgrade in the run succeeds, and stop before that if a Foghorn replica fails.
With `--skip-validation`, success means deployed, not confirmed healthy.
Other commands that set or publish a target do not check Foghorn's version:
`cluster provision`, `edge provision` with a cluster manifest, and
`cluster releases publish` or `target`. Publishing a release also moves every
target that follows its channel instead of naming a version. Use those commands
only once every replica is upgraded.

`cluster releases target sync` and the commands that set targets as part of a
rollout (`cluster release apply`, `cluster upgrade --all`, `cluster provision`
and `edge provision` with a cluster manifest) preserve an existing pause and
create new targets unpaused. Edges of unpaused clusters update automatically.
Channel followers are temporarily held on their old release before publication;
the final target save lifts that hold. Targets outside the manifest are not
changed, but unpaused followers can start the published release. `releases
publish` holds nothing. `releases target pause` and `target unpause` are
optional manual holds.

While a target is paused, Foghorn does not continue unfinished updates of its
cluster. Before their first write, these commands therefore check every edge of
each cluster whose target they would save, and stop if an update can be running
or its state is not known. They use Quartermaster's complete list of edges and
Foghorn's saved state of each edge, for any release. They do not use the versions
that the edges report. An edge is skipped only if Quartermaster has it as
`retired` or `evicted` and Foghorn does not report it. Quartermaster v0.3.16 does
not stop the machine of such an edge from connecting again. An edge without a
saved update state passes, so a lost or restored Foghorn database can hide an
update. The check also cannot see an earlier update that a later one replaced in
the saved state, and an update can start after it. Commands that also change the
services check only after that, so the check does not protect an update from the
replacement of Foghorn. `releases target pause` makes the same check, also for a
target that is already paused, but lets an operator accept the risk.

These commands send `SetClusterReleaseTargetRequest.conditional`, with the target
as they read it. Quartermaster saves it only while every stored value and
`updated_at` are still the same. Only `conditional` is set: a replica without
that field saves from `target` without a check, and refuses the request when
`target` is empty. `releases target set` and `releases target pause` save through
`target`, so both can overwrite a newer change. `releases target pause` does not
publish, and works with Quartermaster v0.3.16. For a tenant owner, the conditional
save and the owner check are in one transaction.

`releases target unpause` sends only `SetClusterReleaseTargetRequest.unpause`. A
replica without that field refuses the request, because `target` is empty. The
request has every manifest target as it was read, and names exactly the other
clusters that are unpaused and pinned to the same version, on any channel, or
following any channel. Quartermaster checks those names. In one transaction it
locks the owners' clusters and then the targets, both in order of cluster ID,
compares every stored value and `updated_at`, and changes only one target's pause.
Two requests for the same targets from the same read cannot both succeed.
Quartermaster can replay the transaction after a database conflict, and a replay
after a saved commit finds a changed target and fails. The caller must therefore
treat any error as unclear, read the targets again and confirm again, except a
refusal by a replica without `unpause`. Quartermaster does not know the manifest,
so it protects only the targets in the request. `releases target set`, older CLIs,
older replicas and direct database changes can still unpause a target, and an
update can start between the CLI's check of every manifest cluster's edges and the
save.

Foghorn reads the targets and then each target's release in separate requests.
A pass that read an unpaused target that follows a channel can therefore start a
release that is published after the target was paused.

`service_version` in the release manifest is **artefact provenance** — which release actually produced the component's bytes — and may differ from `platform_version` per component. A `v0.2.40` release manifest can legitimately list `helmsman` with `service_version: v0.2.37` when helmsman's source was unchanged since v0.2.37; that older string flows through into `quartermaster.edge_releases.components_json.helmsman.version` and matches what edge nodes already report in `foghorn.node_components.current_version`, so reconciliation correctly decides "no-op." Config-schema versions are reported for visibility and compatibility checks; runtime configuration changes still flow through the existing ConfigSeed path, not release artifact convergence. Provider provision and `cluster upgrade --all` runs publish the selected GitOps release manifest into `quartermaster.edge_releases` and sync every manifest cluster to the selected track/version. `frameworks cluster releases publish` and `frameworks cluster releases target set` are platform repair/override commands, not the normal release path.
Release rows must include at least one updateable native edge component (`helmsman`, `mist`, or `caddy`); config-schema-only rows are rejected because they do not drive runtime convergence.
Rollout-plan JSON only accepts controls that are implemented by the current reconciler, such as canary, batch size, and error-abort limits. Capacity-floor fields are rejected until disruptive drain rollouts need them.

MistServer is special because most runtime work is process-per-session. A new Mist release can rebuild every binary and still not require a node drain. The default Mist apply strategy is therefore `rolling_stage`: Helmsman downloads and verifies the complete Mist bundle, stages a rollback copy, atomically replaces each release-owned file inside the stable Mist install directories, and installs `MistController` last. Keeping the canonical `bin/` directory in place is required by Mist's built-in rolling restart, which locates replacement executables through `/proc/self/exe`. Helmsman then sends `USR1` only to the controller angel/main process. The controller preserves and re-adopts its protocol listeners, and each listener rolls itself while its detached per-connection children continue. Existing live inputs and processing workers are not controller-owned children and keep running. New listeners, sessions, inputs, and processing workers resolve the replaced binaries from the canonical install path. On Linux, Helmsman does not report success or stamp the new component version until the angel's `/proc/<pid>/exe` is the installed controller inode.

Foghorn should only enter cordon/drain/warm for Mist when the release manifest carries an explicit machine-generated update contract that requires it. That contract must come from the MistServer release pipeline, not operator CLI metadata and not checksum diffs. The `Livepeer-FrameWorks/mistserver` workflow currently publishes native tarballs and Docker digests; the next required release-pipeline change is to publish a Mist update contract with each release and have the monorepo GitOps manifest import it with the `external_dependencies.mistserver` entry.

The reconciler may re-drive or restore a draining node only when the persisted operational-mode owner is `update-orchestrator`. An operator-owned drain or maintenance fence is never cleared by release reconciliation, even if an older update-state row still exists for that node.

## Service Responsibilities

| Component                | Role                                                                    | Data                                             |
| ------------------------ | ----------------------------------------------------------------------- | ------------------------------------------------ |
| Helmsman (`api_sidecar`) | Edge orchestrator, MistServer trigger forwarder, gRPC stream to Foghorn | Operational state, stream counts, trigger events |
| MistServer               | Media server, RTMP/E-RTMP ingest, HLS/DASH output, transcoding          | Stream data, client connections, codec info      |
| Caddy                    | TLS termination, reverse proxy, ACME cert management                    | Certificates, access logs                        |

## Platform Differences

### Filesystem Layout

| Purpose             | Linux                        | macOS system domain                    | macOS user domain                    |
| ------------------- | ---------------------------- | -------------------------------------- | ------------------------------------ |
| Edge workdir        | `/opt/frameworks/edge/`      | n/a                                    | n/a                                  |
| Native binaries     | `/opt/frameworks/{service}/` | `/usr/local/opt/frameworks/{service}/` | `~/.local/opt/frameworks/{service}/` |
| Configuration       | `/etc/frameworks/`           | `/usr/local/etc/frameworks/`           | `~/.config/frameworks/`              |
| TLS certificates    | `/etc/frameworks/certs/`     | `/usr/local/etc/frameworks/certs/`     | `~/.config/frameworks/certs/`        |
| Internal CA bundle  | `/etc/frameworks/pki/ca.crt` | `/usr/local/etc/frameworks/pki/ca.crt` | `~/.config/frameworks/pki/ca.crt`    |
| Logs                | `/var/log/frameworks/`       | `/usr/local/var/log/frameworks/`       | `~/.local/var/log/frameworks/`       |
| Service definitions | `/etc/systemd/system/`       | `/Library/LaunchDaemons/`              | `~/Library/LaunchAgents/`            |
| Caddy data          | Docker volumes or `/var/lib` | managed by native Caddy                | managed by native Caddy              |

macOS system-domain paths follow Homebrew conventions (`/usr/local/` prefix). Local `frameworks edge deploy` without `--ssh`, and lower-level `frameworks edge provision --local`, use the user-domain paths and do not require admin privileges.

### Service Management

| Action  | Linux (systemd)                         | macOS (launchd)                                                              |
| ------- | --------------------------------------- | ---------------------------------------------------------------------------- |
| Start   | `systemctl start frameworks-helmsman`   | `launchctl kickstart system/com.livepeer.frameworks.helmsman`                |
| Stop    | `systemctl stop frameworks-helmsman`    | `launchctl kill SIGTERM system/com.livepeer.frameworks.helmsman`             |
| Restart | `systemctl restart frameworks-helmsman` | `launchctl kickstart -k system/com.livepeer.frameworks.helmsman`             |
| Enable  | `systemctl enable frameworks-helmsman`  | `launchctl bootstrap system <plist>`                                         |
| Status  | `systemctl status frameworks-helmsman`  | `launchctl print system/com.livepeer.frameworks.helmsman`                    |
| Logs    | `journalctl -u frameworks-helmsman`     | `tail -f /usr/local/var/log/frameworks/com.livepeer.frameworks.helmsman.log` |

For local user-domain launchd, replace `system/` with `gui/$(id -u)/` and use `~/.local/var/log/frameworks`. launchd plists use `RunAtLoad: true` and `KeepAlive: true`; the role loads and starts them during provisioning.

### Process isolation

MistServer runs media from the network and the commands its inputs and
processes start, so the edge keeps it away from what only Helmsman and Caddy
need. Mist and Helmsman share the `frameworks` account: Helmsman signals the
controller for rolling reloads and reads its `/proc` entries to confirm them,
which needs the same account. Isolation therefore comes from what each process
can see, not from file ownership.

- **Native Linux.** The `frameworks-mistserver` unit mounts the file system
  read-only (`ProtectSystem=strict`) except the Mist config file and the edge
  storage path, hides `/etc/frameworks`, `/var/lib/frameworks/helmsman`,
  `/etc/caddy`, `/var/lib/caddy` and `/run/caddy`, gives Mist a private `/tmp`,
  shows it only its own processes (`ProtectProc=invisible`), drops every
  capability and denies mount, module, raw I/O, reboot and swap system calls.
  Device access is not restricted, so GPU, VAAPI/QSV, OpenVINO and capture
  devices open as before. systemd reads the env file before it hides
  `/etc/frameworks`. The edge role creates the hidden directories before Mist
  first starts; the sandbox applies when the controller next starts (a USR1
  reload keeps the running one's), which `edge provision` reports as a pending
  restart. The `frameworks-helmsman` unit can write only the install root
  (`/opt/frameworks`, for its own, Mist's and Caddy's updates),
  `/etc/frameworks`, the Caddyfile directory, its state and trigger WAL and the
  edge storage, and runs with no devices, no capabilities and the
  `@system-service` system calls. It alone holds the `caddy` group
  (`SupplementaryGroups=`); the role removes the account from that group.
  Helmsman marks itself not dumpable at start, so a process of the account
  cannot read its environment or memory or enter its mount namespace through
  `/proc/<pid>`. vmagent, the other process of the account, gets the same kind
  of sandbox so its `/proc/<pid>/root` exposes nothing more.
- **Caddy admin API.** Native Linux and the edge image serve it on
  `/run/caddy/admin.sock` (mode 0660, group `caddy`, directory 0750), never on
  TCP. A native Linux Caddy serves only its metrics on `127.0.0.1:2019` for
  the edge vmagent; the edge role moves an installed Caddyfile's TCP admin
  line to the socket and loads it through the old address once.
- **Edge image.** s6 has no per-service mount namespaces, so Mist can still
  write what the account owns inside the container. It runs without the
  `caddy` group and Helmsman is not dumpable.
- **Commands from Mist's configuration.** Mist runs each command its
  configuration names (ts-exec sources such as the marketing demo loop, the
  FFMPEG process, executable triggers), once `MIST_ALLOWED_COMMANDS` allows
  it, through `MistUtilSandbox`, which confines it with Landlock and seccomp
  before it starts. The `frameworks-mistserver` unit and the edge image's Mist
  run script set the same policy in Mist's environment:
  `MIST_CONFIGURED_READ_PATHS` grants the system (`/usr`, `/lib`, `/lib64`,
  `/bin`), the loader cache, TLS, font, time zone, name-service and GPU driver
  configuration under `/etc`, and the demo media folder
  `/var/lib/frameworks/demo`, never `/etc/frameworks`, Mist's config or the
  edge storage; nothing is writable, since the command's output reaches Mist
  through pipes; `MIST_CONFIGURED_NET=none` blocks TCP, UDP where the kernel
  can, MPTCP and io_uring; device nodes keep the helper's default, every GPU,
  capture and accelerator node (never `/dev/shm`), so hardware encoding works
  as before. Mist's own transcoding (`MistProcAV`, Livepeer, thumbnails) is not
  a configured command and is not affected. `MIST_CONFIGURED_SANDBOX=optional`:
  on a kernel without Landlock Mist logs one warning and runs these commands
  unconfined, and `cluster doctor` warns about the missing Landlock; where the
  kernel has Landlock but the helper cannot apply a rule, or its Landlock is
  too old to keep the network off (before Linux 6.7), the command does not
  run. A Mist release without the helper ignores these variables. The stack's
  edges set the network on for their curl source and `required`.
- **macOS.** launchd offers no equivalent sandbox; Mist, Helmsman and Caddy run
  as one user and Caddy's admin API stays on loopback TCP. macOS has no
  Landlock, so its launchd plist sets no `MIST_CONFIGURED_*` variables and
  configured commands run unconfined there.

### Host baseline

The edge role applies the edge host baseline (node_tuning's sysctls, limits
and resolver policy, and removal of the host files earlier releases wrote) on
every `edge provision`, `edge deploy` and `cluster nodes add`. A Linux edge,
native or container, uses host networking, so the host's sysctls are the
edge's. A host-baseline-only change applies without a drain and without
restarting MistServer, Caddy or Helmsman or recreating the container.

Platform-managed edges (`edge_host_policy: managed`) also get the fleet OS
policy (apt, needrestart, timers, snapd). A self-hosted edge gets only the
host baseline, after the CLI shows the plan (files and content, sysctl
changes, obsolete files and backups, the restarted service, later sysctl.d
overrides) and the operator confirms it (`--yes` confirms in advance).
Flags on `edge provision` and `edge deploy`:

- `--host-baseline=apply|check`: `check` shows the plan and changes nothing
  (`--tune=false` is a hidden alias).
- `--keep-local-discovery`: keep systemd-resolved's LLMNR and mDNS listeners.
- `--yes`: apply the self-hosted plan without asking.

On a self-hosted machine `frameworks edge tune` shows the plan and `sudo
frameworks edge tune --write` applies it locally with the same role tasks; an
`edge init` stack on a Linux host warns until it is applied. On macOS the
compose file's VM sysctls and `edge-tuning` oneshot take node_tuning's values.
`cluster doctor` reports drift (`Source-port range on`/`Listeners on` each
edge) with the fix, and never changes the host itself. See
`docs/architecture/os-tuning.md` (Edge host baseline).

### Preflight Checks

| Check             | Linux                                                                       | macOS                                                                  |
| ----------------- | --------------------------------------------------------------------------- | ---------------------------------------------------------------------- |
| Service manager   | `systemctl` in PATH                                                         | `launchctl` in PATH                                                    |
| Sysctl tuning     | `/proc/sys/net/core/*`                                                      | Skipped                                                                |
| Shared memory     | `/dev/shm` mounted                                                          | Skipped (macOS uses different IPC)                                     |
| Port availability | `ss`/Docker checks for remote provision; Go `net.Dialer` in local preflight | `lsof` for remote/native provision; Go `net.Dialer` in local preflight |
| Disk space        | `/`, `/var/lib`                                                             | `/`, `/usr/local`                                                      |

### Helmsman Edge API

Curated read-only HTTP API on Helmsman for tray app and external tooling. Auth accepts a bearer JWT or API token and forwards validation to Foghorn, which accepts it only from the tenant that operates the node: the API lists every tenant's streams and clients on it. Helmsman caches results with a TTL.

```
GET /api/edge/status      — operational mode, uptime, version
GET /api/edge/streams     — active streams with viewer counts, bandwidth
GET /api/edge/streams/:id — detailed stream info (codecs, clients, source)
GET /api/edge/clients     — active client connections
GET /api/edge/health      — Helmsman/MistServer reachability from the local monitor
GET /api/edge/metrics     — bandwidth, CPU, memory snapshot
```

Data comes from Helmsman's in-memory state (already tracked from polling and triggers) plus selective MistServer API queries for client-level detail. No MistServer setters exposed.

## Key Files

- `cli/cmd/edge_deploy.go` — one-command Bridge-backed deploy flow
- `cli/cmd/cluster_nodes.go` — cluster-level node add/list/drain/fence commands
- `cli/cmd/edge.go` — lower-level provision/init/status/doctor/mode commands
- `cli/pkg/provisioner/edge.go` — `EdgeProvisioner`, preflight, HTTPS validation, detect
- `cli/pkg/provisioner/edge_role.go` — Ansible role handoff and native binary pin resolution
- `cli/internal/templates/edge.go` — manual compose/.edge.env templates (container + native)
- `edge/` — single edge image: Dockerfile, s6-rc service tree, `stage-dist.sh`
- `scripts/edge-dev-dist.sh` — stages `edge/dist/` for the dev compose `edge` service
- `api_sidecar/internal/edgeseed/` — container init-seed (dirs, binary install, bootstrap config)
- `api_sidecar/internal/updater/procctl*.go` — systemd/launchd/s6 service-control seam
- `ansible/collections/ansible_collections/frameworks/infra/roles/edge/` — container/native edge role
- `cli/internal/preflight/preflight.go` — `HasServiceManager()`, OS-aware checks

## Gotchas

- `ss` doesn't exist on macOS. Remote/native provisioning uses `lsof` there; local `edge preflight` uses Go checks.
- MistServer disables shared memory on darwin automatically (`meson.build` line 62).
- The .pkg installs CLI + tray app, not the edge stack. Edge deployment is done through `frameworks edge deploy`; `frameworks edge provision` is the lower-level/manual entry point.
- Edge provisioning pins release artifacts in both modes (native binary pins, container image digest). Without `--version` it defaults to the stable release channel.
- launchd service labels: `com.livepeer.frameworks.{helmsman,caddy,mistserver}`. The uninstaller and provisioner must agree on these names.
- Container-mode `frameworks edge logs caddy|mistserver|helmsman` all map to the single `edge` container's interleaved stdout.
- Management commands (`edge status/update/logs/doctor/drift`) resolve the compose project automatically: `./docker-compose.edge.yml` (from `edge init`) or `/opt/frameworks/edge/docker-compose.yml` (Ansible-provisioned). `--dir` overrides.
- Remote macOS container deploys require Docker Desktop with "Allow the default Docker socket to be used" enabled (or OrbStack): the Ansible play escalates, and root must reach the daemon. The role probes `docker info` and fails with that guidance.
- The edge image bakes the helmsman version the release manifest advertises — including carry-forward releases, where the image job downloads the carried tarball from the baseline release instead of expecting a fresh build.
- The edge container's `/opt/frameworks` and `/data/storage` volumes should be local filesystems for predictable atomic rename, capacity reporting, and media I/O behavior. On macOS prefer named volumes over virtiofs binds for I/O speed.
