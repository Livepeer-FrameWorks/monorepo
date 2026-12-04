# RFC: Fast release convergence (plan once, touch only what differs)

Status: draft for maintainer review.

## Problem

`frameworks cluster release apply` re-proves every step on every host, every run. On a converged cluster, or on the
rerun of an interrupted apply, nearly all of the time is spent establishing that nothing needs to change.

Measured on the production v0.3.16 rerun of 2026-11-29 (all of these steps were already converged; the timings come
from timestamping each line of the apply log):

| Step | Units | Wall time | Per unit |
|---|---|---|---|
| Node baseline + tuning | 11 hosts, 4 waves | ~5 min | |
| Privateer + mesh gate | 11 hosts, 4 waves | ~3 min | ~25 s per wave |
| Redis (servers + Sentinels) | 14 instances, serial | ~7 min | 26-30 s EU, 36-44 s US |

That is ~15 minutes before Yugabyte starts. US hosts are ~40% slower than EU hosts for the same role: the cost is
dominated by per-task SSH round trips from the operator's machine, not by work on the hosts.

## Where the time goes today

One `ansible-playbook` process per (host, role, action), with a single-host temp inventory, no forks, no fact cache
(`cli/pkg/provisioner/role_provisioner.go` `runWithOptions`). An unchanged step costs:

- a check-mode run (`provisionInspectChanges`, `cli/cmd/cluster_provision.go:1431`), and
- a validate run, which runs even when the check found nothing (`cli/cmd/cluster_provision.go:6669`), and
- for Redis and ClickHouse a third `--check --tags init` run; for Postgres instances a real `--tags init` every time
  (`infrastructureInitializePrecheckReliable`, `:6883`); for Yugabyte a second `--check` per node for tserver drift
  (`yugabyte_convergence.go:196`).

Every playbook process also:

- spawns `ansible-galaxy --version` and re-parses every collection's `meta/runtime.yml` (`ansiblerun/collection_compat.go:94`);
- re-runs the vars builder, which sends an uncached `uname -sm` over SSH (`provisioner/base.go:126`);
- gathers facts again (full facts for privateer, nginx, caddy, prometheus_stack, chatwoot, listmonk, service_bootstrap);
- loads the SOPS vars plugin.

Per-step gates run whether or not anything changed: the fresh-SSH-login gate after each baseline wave, the mesh-health
gate after each Privateer wave (~N+2 serial execs per host), Redis replica-sync and Sentinel-quorum waits, and the
Foghorn media-cell gate in upgrades. The upgrade phase opens a new SSH pool per service (`cluster_upgrade.go:460`),
re-reads migration ledgers per service, and runs one `--check` per replica, mostly one replica at a time (CONTROL tier).

Estimated total for an ~11-host cluster where nothing changes: ~150 `ansible-playbook` processes plus ~150
`ansible-galaxy` spawns, ~110 of them strictly serial (estimate from the code walk, not yet counted on a run).

What already exists and is unused by `release apply`:

- `cluster diff` (`cli/cmd/cluster_diff.go`): desired vs observed with typed kinds, `inspectClusterDiffTargets`
  concurrency 6, but covers only services, interfaces and observability, and still uses check mode for every target.
- `detect.Fingerprint` + `detect.ProbeSHA256` (`cli/pkg/detect/fingerprint.go`): expected sha256 per file, all paths
  probed in one SSH call per host. Only `serviceRoleFingerprint` (native Go services: binary sentinel, env, unit)
  implements it (`cli/pkg/provisioner/service_role.go:904`).

## What the roles manage (feasibility of computing desired state in Go)

From an inventory of the 16 control-plane roles: 59 templates (~1,900 lines) plus ~50 inline `copy: content:` blocks.
The templates read almost no Ansible facts; every cross-host value is already computed in Go and passed as vars.
Of ~466 state-changing tasks: files/dirs/users/sysctl 35%, rendered files 21%, systemd state 18%, imperative 9%,
artifacts 9%, packages 8%.

- Easy to fingerprint from Go: go_service (done), node_tuning, kafka_mirrormaker, prometheus_stack, caddy (already
  rendered in Go for docker mode), nginx (likewise, needs the host nginx version), kafka configs.
- Hard: yugabyte (release symlink, deferred-restart receipt, THP runtime, YSQL init), clickhouse (idealista's 1,700
  template lines, regex patch), postgres (geerlingguy `lineinfile` edits, initdb, roles), redis (runtime config owned
  by Sentinel/`CONFIG REWRITE`), privateer (PKI set-containment checks, resolvectl path in a unit), edge.
- Check mode is blind to some state today: service enabled/running for most roles (covered only by `detect`), owner
  drift where `owner: omit if ansible_check_mode`, and runtime state behind gated `command`/`shell` (THP,
  `sysctl --system`, topic and database creation). A Go probe would see more than check mode does now.

## Prior art

The fast systems compare identifiers instead of re-running the procedure: Nix (store-path hashes; restart only units
whose file changed), bootc/OSTree (image digest), Nomad `job plan` (no-op exit code, `-check-index` against stale
plans), Terraform (saved plan). pyinfra is the closest to the requested shape: facts collected once in parallel,
operations diffed on the controller before anything runs. Within Ansible, the largest native lever is one playbook over
all hosts with forks instead of one process per host; fact caching saves 1-5 s per process. Mitogen is maintained
(v0.3.55 supports Ansible 15) and measures ~7x faster, but it is a third-party strategy plugin, a mechanism Ansible has
deprecated; not a foundation.

## Proposal

The design goal is the maintainer's: compare the whole manifest with the whole cluster once, up front, and run only
the steps that differ. Desired state comes from the manifest and release artifacts; actual state is always probed from
the hosts (no stored "applied" marker is trusted as authority, so hand-made drift is still seen). The migration ledger
stays the authority for migrations.

### Stage 1: remove repeated work (no new architecture)

Each item lands with a test that fails on today's behaviour.

1. Validate only steps that changed; an unchanged running step gets a Go health probe (unit active, health endpoint)
   instead of a full validate playbook.
2. One ansible compatibility check per CLI process, not per playbook.
3. Cache remote OS/arch per host per apply.
4. Fact cache (`jsonfile`) in a per-apply run directory; `gather_subset: [min]` where full facts are not used.
5. One SSH pool for the whole apply; reuse detect results between the source floor, upgrades and the auth verify.
6. Fold Redis/ClickHouse init checks and the Yugabyte tserver drift check into the step's main check run; give
   Postgres init a reliable precheck (probe roles, databases, extensions) instead of always running it.
7. Gates that only prove health on unchanged hosts (mesh, Redis sync/quorum, SSH login) run once per phase in parallel,
   not per wave; per-wave gating stays for waves that changed something.

Expected effect: roughly half the playbook processes and none of the galaxy spawns. Per the maintainer's sequencing
decision, these items are built as part of stage 2 instead of as a separate stage.

### Stage 2: a batch plan before any change

A new first phase of `release apply` (and the engine behind `cluster diff` and `--dry-run`):

1. Probe: one SSH script per host, all hosts in parallel, returning JSON with file hashes, unit states
   (`ActiveState`, `NeedDaemonReload`), install sentinels and release symlinks, package versions, runtime sysctl/THP,
   and the cheap service-level probes already used by gates (Yugabyte masters, Kafka quorum, Redis role).
2. Desired: per-role fingerprints computed in Go (today only go_service).
3. Roles without a complete fingerprint: one multi-host `ansible-playbook --check` per role over all of that role's
   hosts with forks, replacing per-host check processes.
4. Output: the plan, the list of (host, step) pairs that differ and why, printed before execution.
5. Execute only the plan, in the existing dependency order and waves, with the existing gates. Re-probe a host right
   before changing it and stop if it moved since the plan.

A converged cluster then costs the probe plus the per-role check runs, in parallel. An interrupted rerun goes straight
to the unfinished steps.

### Stage 3: render config in Go, role by role

Move rendering of each role's files into the CLI, as already done for go_service env and unit files, with a byte-parity
test per file (`service_role_test.go:743` is the pattern). The role then only places files, installs artifacts and
restarts. Each ported role drops out of stage 2's check runs; the plan for that role becomes the probe alone.
Order: node_tuning, kafka_mirrormaker, prometheus_stack, caddy, nginx (also removes the docker/native duplicate),
kafka, node_baseline, yugabyte configs, privateer. External roles (idealista.clickhouse, geerlingguy.postgresql) stay in
check mode until replaced by our own templates.

### Stage 2 design

**Plan model** (new package `cli/pkg/convergeplan`):

- `Plan{Steps []PlannedStep, ProbedAt}`; `PlannedStep{Host, Step, Component, Verdict, Reasons, Evidence}`.
- `Verdict`: `noop` (converged and healthy), `converge` (state differs), `restore` (installed, not running),
  `install` (absent). There is no "unknown" verdict that skips: a step whose survey fails is `converge`.
- `Reasons` reuse `orchestrator.DiffKind` (binary, env, unit, cert, infra) plus `runtime` (unit state, sysctl, THP) and
  `init` (database, roles, topics).

**Survey contract per role**, added to `RoleProvisioner` next to `Fingerprint`:

- `ProbeSpec(config) detect.ProbeSpec`: the read-only facts the role needs from the host: file paths to hash, unit
  names, sentinel paths, release symlinks, package names, sysctl keys, and named read-only commands (the same probes
  the role's check-mode tasks already run with `check_mode: false`).
- `Survey(desired config, probe result) (Verdict, Reasons, complete bool)`: `complete` is true only when the role's
  fingerprint covers all of its managed state. Today that is go_service only; stage 3 widens it.

**Probe**: `detect.ProbeHost(ctx, pool, host, specs)` merges every spec for a host into one shell script and returns
JSON. All hosts run in parallel over the release's single SSH pool. It replaces the per-step `detect` chains,
`uname -sm` (which comes back in the same JSON) and the mesh-gate probe loop.

**Check batching** for roles whose survey is not `complete`: one `ansible-playbook --check` per role over every host
that runs it, `forks` = host count. Per-host vars move from extra-vars into the temp inventory's `host_vars`. Because a
role's `vars/` outranks inventory `host_vars` (extra-vars outrank both today), a unit test fails when any key a vars
builder sets also appears in a role's `vars/` or in its `set_fact` names. The per-host recap is already parsed by
`RecapOutputer`; it is keyed by host.

**Execution** consumes the plan:

- `noop`: no Ansible. The decided Go health probe runs instead of validate: unit `ActiveState=active` plus the
  service's health endpoint where it has one.
- `converge`/`restore`/`install`: provision without a separate check run, because the plan already holds it. Before
  touching a host, re-probe it and stop if its probe result changed since the plan.
- Waves keep their order and size. The decided gate rule: a wave gates before the next wave only if it changed
  something; unchanged waves are covered by one parallel health check of the whole phase at its end.
- Init (Postgres roles and databases, Redis/ClickHouse init, Kafka topics) gets read-only probes in the spec
  (`SELECT` roles and databases, topic describe), so init runs only when they differ.
- Migrations: Go computes the pending set from one ledger read per engine and skips the migrate playbook when it is
  empty; the role keeps applying files and writing the ledger.
- Upgrades: the plan covers platform-service replicas through the go_service fingerprint, plus the PKI checks the
  role does today. One SSH pool for the whole apply.

**Surfaces**: `cluster diff` and `release apply --dry-run` print the same plan. Edge hosts are never in it.

**Tests that fail first**:

- A converged fixture cluster (fake executor that counts `ansible-playbook` invocations, fake probe results): today's
  code runs one or more check plus validate processes per step; the target is zero for complete roles and one
  multi-host check per incomplete role.
- A drifted file, a stopped unit, a missing Postgres role and a changed artifact each produce `converge`/`restore`
  with the right reason.
- A probe result that changes between plan and execution stops the apply.
- The vars-precedence collision test above.
- The invocation counts above run in `make test-cli`. Wall-clock before and after is measured with
  `release apply --dry-run` on staging, the only CLI-provisioned cluster besides production; the compose stack on
  remotedev does not exercise Ansible roles.

## Out of scope

- Markers/stamps as the source of truth for "converged" (they hide drift).
- Mitogen, ansible-pull, Nix/bootc.
- Edge hosts: they converge through their own rolling flow, never through `release apply`.

## Related defects found while measuring

- The CLI can exit on SIGINT/SIGTERM while its `ansible-playbook` child keeps running, orphaned (observed on the
  production apply): go-ansible returns when its output readers stop, and the CLI exits before the context kill.
- `foghorn/v0.3.16/expand/006_pull_ingest_sessions.sql` took 34 minutes for 12 DDL statements on an empty table with
  zero retries: Yugabyte DDL cost under production connection load, to be investigated separately.

## Maintainer decisions (2026-11-29)

1. Validate on a converged step: "Go health probe".
2. Health-only gates: "Per wave only if changed".
3. Sequencing: "Straight to stage 2".
