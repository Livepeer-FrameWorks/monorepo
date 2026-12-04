# RFC: Fast release convergence (ask once, touch only what differs)

Status: stage 2 is implemented on branch `claude/fast-convergence-20261204` and measured on staging with
`release apply --dry-run`. A real apply with this CLI has not been run. Not merged.

## Problem

`frameworks cluster release apply` re-proved every step on every host, every run, one step at a time. On a converged
cluster, or on the rerun of an interrupted apply, nearly all of the time went into establishing that nothing needs to
change.

Measured on staging (7 hosts, already on v0.3.17) with `release apply --version v0.3.17 --dry-run`, the CLI built from
`56d2799145`, every line timestamped:

| Stage                                                  | Before              |
| ------------------------------------------------------ | ------------------- |
| Preflight (artifacts, earlier releases complete)       | 74 s                |
| Host convergence (78 steps)                            | 1060 s              |
| Expand migrations                                      | 90 s                |
| Service upgrades (23 services, 63 replicas)            | 1005 s              |
| Quartermaster bootstrap reconcile                      | 9 s                 |
| Release-pinned dependencies (6 hosts)                  | 102 s               |
| Postdeploy migrations, Purser and Commodore reconciles | 75 s                |
| **Total**                                              | **2415 s (40 min)** |

Production (11 hosts) showed the same shape on the v0.3.16 rerun of 2026-11-29: about 15 minutes before Yugabyte
started, 26-44 s per Redis instance.

## Where the time went

- One `ansible-playbook` process per (host, role, action), run one after another: a check-mode run, then a validate
  run even when the check found nothing, and for Redis and ClickHouse a third check for the init tag. A check is
  9-14 s on staging, 41 s for a Yugabyte node.
- Every SSH command the CLI itself runs is a new connection (`ControlPath=none`, deliberately: a dropped shared
  master used to hang release commands), 0.6 s to an EU host from the operator's machine and more to the US. Detectors,
  gates and preflights each ran several, serially. The mesh gate ran 3 + (hosts - 1) commands per host.
- The pre-deploy gate of every service re-read the state of every required data migration (12 on staging, about 2 s
  each): 23 services x 24 s, more than half of the upgrade stage.
- Migration ledgers, baseline markers and service database states were read one database at a time.
- Every playbook run spawned `ansible-galaxy --version`, and every role render ran `uname -sm` over SSH.

## What was built

### The cluster survey

Each step asks two questions before it changes anything: is the service installed and running, and would its role
change the host. The survey (`cli/cmd/converge_survey.go`) asks those questions for all steps at once, at most 16 at
a time and 4 per host, keeps the answers, and prints what it found: the host survey before the confirmation prompt,
the replica survey before the first upgrade. From the staging run:

```
Host survey (90 step(s), read-only)
  90 step(s) on 7 host(s) surveyed in 1m40s: 90 converged, 0 to change or check again

Replica survey (63 step(s), read-only)
  63 step(s) on 7 host(s) surveyed in 42s: 57 converged, 6 to change or check again
    chartroom on fw-stg-eu-1: not on the release's artifact (v0.3.17-rc1 -> v0.3.17)
```

Each step then reads its answer instead of asking again. The questions are the steps' own: the same playbook, tags
and extra-vars, one process per host as before, run side by side. Nothing about how a role is invoked changed.

An answer is reused only while it still describes the host:

- the step renders the same playbook, tags and role variables the survey asked about. The key is a hash of them
  (`provisioner.InspectionKeyer`); a service role's bootstrap gRPC leaf, issued anew on every render and written only
  when the installed pair is unusable, counts as present or absent, not by its bytes;
- since the survey asked, no run of that role changed any host and no host-level role (node baseline, node tuning)
  changed that host. Every role run outside check mode is recorded (`provisioner.RecordMutation`);
- it is younger than 15 minutes.

A step whose answer is missing or no longer holds asks for itself, exactly as before. A failed survey question is not
an answer. Before each stage starts, the answers that no longer hold are asked again together, so a long release does
not fall back to asking host by host.

The upgrade stage has its own survey right before the first upgrade (fresh answers): each replica's installed state
and, for a replica already on the release's artifact, its role check. In a dry run it also runs the `--check --diff`
preview of every replica the release would change, and the dry run prints what each printed.

### A converged step runs no role

A step its precheck found converged no longer runs the role's validate play. The probe that found the service running
is its health check; a generic service role is also asked once for its readiness URL from the host
(`provisioner.HealthProber`). When the probe failed or the readiness probe does not pass, the role's validation runs
and decides, as before. A step that changed still validates through its role.

### Gates gate what changed

A gate between waves exists to stop a rollout that breaks something. The new-SSH-login gate (node baseline), the mesh
gate (Privateer) and the Redis sync and quorum gates now gate the hosts a wave or step changed before the next
starts, and prove the unchanged hosts healthy once, together, afterwards. The mesh gate asks each host everything in
one command and all hosts at once.

### A release reads each fact once

- Required data-migration states are read at once, and a state read as completed is not read again by the gates of
  later services (it stays completed).
- A schema gate (expand applied, earlier postdeploy applied, baseline floor) that passed is not read again; the gates
  of all services are read at once before the first upgrade, and each upgrade prints what its gate reported. The
  baseline-floor guard that passed before expand is not read again before postdeploy. Only a pass is kept.
- Ledgers, baseline markers and service database states are read four databases at a time.
- The ansible-core version and each host's architecture are read once per process.

### Related defect fixed

`ansible-playbook` outlived a CLI that died without running any code (killed, or SIGPIPE when its output pipe
closed): a playbook kept polling a migration for days after the v0.3.16 apply that started it was gone. Each playbook
now has a guard process that ends it when the CLI's end of a pipe closes (`cli/pkg/ansiblerun/parent_guard.go`).

## Why not one multi-host check per role

The first draft of this RFC proposed one `ansible-playbook --check` per role over all its hosts, with per-host
variables moved from extra-vars into inventory `host_vars`. That changes variable precedence (12 roles carry a
`vars/` directory, which outranks `host_vars`; extra-vars outrank everything) and so changes what a check means. Running
the unchanged per-host checks side by side gets the same wall-clock gain: the cost is SSH round trips per task, not
local process start.

## Measured result

Same cluster, same command, CLI built from the branch (the operator's machine was at load average 50-87 during both
runs):

| Stage                                                  | Before              | After             |
| ------------------------------------------------------ | ------------------- | ----------------- |
| Preflight                                              | 74 s                | 23 s              |
| Host survey                                            | -                   | 112 s             |
| Host convergence                                       | 1060 s              | 6 s               |
| Expand migrations                                      | 90 s                | 49 s              |
| Replica survey and migration gates                     | -                   | 76 s              |
| Service upgrades                                       | 1005 s              | 8 s               |
| Quartermaster bootstrap reconcile                      | 9 s                 | 9 s               |
| Release-pinned dependencies                            | 102 s               | 0 s               |
| Postdeploy migrations, Purser and Commodore reconciles | 75 s                | 32 s              |
| **Total**                                              | **2415 s (40 min)** | **315 s (5 min)** |

All 147 role checks of the stages were answered by the surveys; none was asked a second time.

## Tests

In `make test-cli`. Failing assertions recorded on the base commit before each change:

- `cluster_provision_task_test.go`: a converged step ran `[detect precheck validate precheck:init detect]`, now
  `[detect precheck precheck:init]`; with a readiness probe `[detect precheck health precheck:init]`.
- `cluster_release_node_baseline_test.go`, `release_rollout_waves_test.go`: a converged cluster got one gate per wave
  (`[ssh-login:regional-eu-1 ssh-login:central-eu-1,regional-us-1]`), now one over every host.
- `cluster_release_redis_convergence_test.go`: an unchanged group's Sentinels were asked one at a time.
- `parent_guard_test.go`: `ansible-playbook (pid 88677) still runs 10s after the command that started it was killed`.
- `collection_compat_test.go`: `ansible-galaxy --version ran 3 times for 3 role runs on one cache, want 1`.
- `inspection_test.go`: `the key changed with the bytes of the issued leaf`.

New behaviour: `converge_survey_test.go` (reuse, voiding by a role run, age, render, failed question, concurrency
bounds, asking again only what no longer holds), `cluster_release_survey_test.go` (a converged fixture cluster runs
no role after its survey; a drifted one changes and validates only what drifted), `mesh_health_test.go` (the probe
script run through `sh` against stand-in commands), `datamigrate_states_test.go`, `survey_gate_test.go`,
`per_database_test.go`.

## Not done

- A real `release apply` with this CLI. The dry run exercises every question and gate read; the role runs, the
  per-wave gates of changed hosts and the unchanged-host gates only run for real.
- Roles that still run on every real apply of a converged cluster: PostgreSQL instance init (its check mode cannot
  tell an initialized instance from a fresh one), Kafka topic init, and the migrate playbooks when nothing is pending
  (the migrate role also reconciles schema ownership, so skipping it needs that step looked at first).
- The dry run of a release that changes services has not been measured: staging already runs v0.3.17, so only
  chartroom's six replicas took the preview path.
- `cluster provision` reads a survey when one is present but does not start one; its batches already run in parallel.
- Stage 3: render role files in Go and compare hashes, role by role, so a converged role needs no check run at all.
  The generic service role already fingerprints its binary, env file and unit; it would be first, which takes the
  role checks out of the replica survey.
- A disposable container cluster the CLI can provision, break and re-apply, so drift and upgrade paths are exercised
  without staging.

## Maintainer decisions (2026-11-29)

1. Validate on a converged step: "Go health probe".
2. Health-only gates: "Per wave only if changed".
3. Sequencing: "Straight to stage 2".
