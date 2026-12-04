# RFC: Fast release convergence (ask once, touch only what differs)

Status: stage 2 is implemented on branch `claude/fast-convergence-20261204`. Its first version was measured on
staging with `release apply --dry-run` and then reviewed read-only by four independent reviewers; the review's
findings are fixed (see [Review](#review-2026-12-04)). A real apply with this CLI has not been run. Not merged.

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

Each step asks three questions: is the service installed and running, would its role change the host, and does the
role's validation pass. The survey (`cli/cmd/converge_survey.go`) asks those questions for many steps at once, at
most 16 at a time and 4 per host, and keeps the answers. It asks nothing a step does not ask and leaves out nothing
a step asks. There are three rounds:

- the host survey, before the confirmation prompt: every host step's service state and role check, so the operator
  sees what the release would change before agreeing to it;
- each stage of the host convergence, when it starts: for its own steps, the service state and the role's
  validation, and any role check that no longer holds;
- the replica survey, before the first service upgrade: every replica's installed state and role check.

From the staging run:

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

- it was asked about the render the step makes. One render of the role (playbook, tags, role variables) both names
  the answer and runs the question (`provisioner.RoleRender`), so an answer is never filed under variables other than
  the ones it was asked with. A service role's bootstrap gRPC leaf, issued anew on every render and written only when
  the installed pair is unusable, counts as present or absent, not by its bytes;
- since the question was asked, the command changed nothing on that host and nothing through that role on any host.
  Every role run outside check mode records itself, and so does every change made without a role run: a Sentinel
  failover, the Yugabyte finalize steps, the service bootstrap playbook (`provisioner.RecordMutation`);
- a role check or a `--check --diff` preview is younger than 15 minutes; a service state or a validation, which
  describe a running process that can stop without anyone changing the host, is younger than 2 minutes.

A step whose answer is missing or no longer holds asks for itself, exactly as before the surveys existed. A failed
question is not an answer: a detector that could not reach its host reports an error, never "not installed". A
command that is cancelled while a survey runs stops there.

The upgrade stage has its own survey right before the first upgrade (fresh answers): each replica's installed state
and, for a replica already on the release's artifact, its role check. Before each service's upgrade the answers of
its replicas that no longer hold are asked again together. In a dry run the survey also runs the `--check --diff`
preview of every replica the release would change, and the dry run prints what each printed.

### Every step is still validated by its role

The role's validate play is what proves a service whose files match is also serving (Yugabyte's YSQL port, an
authenticated Redis PING on every bind address, Kafka's API and quorum, a ClickHouse client query, and so on), and
Yugabyte's validation also records the node's successful bootstrap. It runs for every step, changed or not. For a
step that changes nothing it runs with the other steps of its stage when the stage starts, instead of after each
step's check; a step that changed validates after its change, as before. A validation that failed in a survey is
not kept: the step runs it again and fails on it.

The first version of this branch replaced the validation of an unchanged step by a probe in Go. The review showed
how much less that proved, and the maintainer chose to keep the role's validation.

### Gates

A gate between waves exists to stop a rollout that breaks something. The new-SSH-login gate (node baseline) and the
mesh gate (Privateer) run after a wave that changed a host, on every host of that wave, before the next wave starts.
A wave that changed nothing is not gated on its own: its hosts pass the same gate once, together, after the last
wave. The mesh gate asks each host everything in one command and all its hosts at once.

The Redis replica-sync and Sentinel-quorum gates are unchanged: they run after every host, changed or not, because
they are what makes the primary's failover safe, and each is one command.

### A release reads each fact once

- Required data-migration states are read at once. A state read as completed is not read again by the gates of
  later services while the command has changed nothing since: a state is read through the installed binary of the
  service that registers the migration, and an upgraded binary can register it differently.
- A schema gate (expand applied, earlier postdeploy applied, baseline floor) that passed is not read again for 15
  minutes; the gates of all services are read at once before the first upgrade, and each upgrade prints what its
  gate reported. The baseline-floor guard that passed before expand is not read again before postdeploy. Only a pass
  is kept. What these gates require only becomes more true while the release runs.
- Ledgers, baseline markers and service database states are read four databases at a time across the whole process.
  Each upload of a SQL file to the database host has a random name.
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

Same cluster, same command, CLI built from the first version of the branch (`8b7141534a`; the operator's machine
was at load average 50-87 during both runs). A dry run validates nothing, in either version, so these figures do
not include the validations a real apply asks at the start of each stage; that has not been measured.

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

After the review fixes (`61b9742936`), measured the same evening as a rerun of the first version, with staging
answering slower than at midday: the first version took 360 s, the fixed one 391 s, 418 s and 468 s (one binary;
the host survey alone varied between 119 s and 163 s). The fixed version adds, in a dry run, a state probe of every
step when its stage starts (about 14 s over the eleven stages) and of every replica before its service's upgrade
(about 30 s over 23 services); the surveys themselves take the same time. All 147 role checks were again answered
by the surveys.

## Tests

In `make test-cli`. Failing assertions recorded on the base commit before each change:

- `cluster_release_node_baseline_test.go`, `release_rollout_waves_test.go`: a converged cluster got one gate per wave
  (`[ssh-login:regional-eu-1 ssh-login:central-eu-1,regional-us-1]`), now one over every host.
- `parent_guard_test.go`: `ansible-playbook (pid 88677) still runs 10s after the command that started it was killed`.
- `collection_compat_test.go`: `ansible-galaxy --version ran 3 times for 3 role runs on one cache, want 1`.
- `inspection_test.go`: `the key changed with the bytes of the issued leaf`.

New behaviour: `converge_survey_test.go` (reuse, voiding by a role run and by any change to the host, the two age
bounds, render, failed question, concurrency bounds, asking again only what no longer holds),
`cluster_release_survey_test.go` (a converged fixture cluster asks each question once and provisions nothing; a
drifted one changes only what drifted; the replica survey answers each upgrade), `mesh_health_test.go` (the probe
script run through `sh` against stand-in commands), `datamigrate_states_test.go`, `survey_gate_test.go`,
`per_database_test.go`.

## Review (2026-12-04)

Four read-only reviews of `56d2799145..8b7141534a` (what a step still checks against the old flow; whether a reused
answer can be wrong; concurrency and failure handling; releases that carry services forward). Each finding below was
confirmed in the code and has a test that failed before its fix; the failing assertions are in
`make test-cli` output recorded before the fixes:

| Finding                                                                                                                                                               | Failing assertion before the fix                                                                                         |
| --------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------ |
| An unchanged step ran no role validation; the Go probe proved only that a unit was active. Yugabyte's bootstrap marker, written by its validation, was never written. | `calls = [detect precheck precheck:init], want [detect precheck validate precheck:init detect]`                          |
| A failing validation of an unchanged step did not fail the release.                                                                                                   | `provisionTask error = <nil>, want the validation failure`                                                               |
| A "running" answer stood for 15 minutes: a service that stopped after the survey was neither restored nor noticed.                                                    | `outcome changed=false running=true, want the stopped service restored`                                                  |
| Redis: with only the primary differing, the failover promoted an unchanged replica and the deferred gate then waited for it to be a replica.                          | `replica on redis-b did not sync with the primary: not reached within 50ms (last: role master)`                          |
| Redis: an unlinked unchanged replica no longer stopped later hosts from changing.                                                                                     | `events = [provision:foghorn/replica:redis-c ...], want no host changed after the unlinked replica`                      |
| Wave gates covered only the changed hosts of a wave, not the wave (the maintainer's decision was per wave).                                                           | `events = [ssh-login:central-eu-1 ssh-login:regional-eu-1,regional-us-1], want [ssh-login:central-eu-1,regional-us-1 …]` |
| Parallel database reads uploaded SQL to a remote path named by the clock, which repeats within a microsecond on macOS: one database could run another's query.        | `remote path /tmp/frameworks-sql-1796398986890181000.sql was handed out twice among 20000`                               |
| A completed data-migration state was remembered for the whole command, also across the upgrade of the service whose binary reads it.                                  | `read 1 times, want the state read again after its service was changed`                                                  |
| A schema gate pass had no age bound.                                                                                                                                  | `gate ran 1 times, want it evaluated again once its pass aged out`                                                       |
| A role run on a host did not void other roles' answers about that host (shared files, directories, packages).                                                         | `TestSurveyAnswerIsVoidAfterAnyChangeToItsHost` (new rule; the old test asserted the opposite)                           |
| Cancelling during a survey was swallowed: the survey returned nothing and the release went on, each step asking for itself.                                           | `surveyCluster` and `refreshSurvey` returned no value; `TestSurveyOfACancelledCommandReportsTheCancellation`             |
| A role detector read a refused SSH connection as "not installed" or "not running"; the survey stored that and the step provisioned a healthy node.                    | `TestDetectByProbesReportsAnUnreachableHostAsAnError` (the detectors had no seam to fail on before)                      |
| The replica survey's state read and `--check --diff` preview had no time bound.                                                                                       | `TestSurveyBoundsTheReadOfAReplicaState`                                                                                 |
| The key of a stored role check and the check itself came from two renders.                                                                                            | `TestRoleRenderNamesAndRunsOneRender`                                                                                    |
| The replica survey had no test.                                                                                                                                       | `TestReplicaSurveyAnswersTheUpgradeOfEachReplica`                                                                        |

Also changed: database reads share one bound of four across the process (the gate prefetch could reach twelve at
once on one host), a Yugabyte ledger or marker read over SSH has 15 s instead of 5 s (it is four connections), and
the parent guard waits with the shell's own `read` instead of `cat`.

Confirmed unchanged by the review: every role is invoked with the same playbook, tags and extra-vars as before; no
role or playbook file was changed in the reviewed range; the file fingerprints of `cluster diff` are untouched and are not an input of
`release apply`; a failed question stores nothing.

Releases that carry services forward: the surveys keep nothing between runs. A carried-forward service keeps the
build label (and, in docker mode, the image digest) of the release that built it, the replica's installed label is
compared with that, and on a match the role check decides. A replica of a carried-forward service whose
configuration is unchanged is left alone; one whose configuration changed converges; a rebuilt service deploys. No
release version is rendered into a service's env file, unit or compose file, so moving from a release candidate to
the stable release restarts nothing that was carried forward.

The review also found defects in the roles themselves that this branch did not cause. They are fixed on the branch
(next section); the survey trusts a role's check, so a check that cannot see a difference hides it from the release.

## Role fixes (2026-12-04)

Each fix has a Molecule scenario that failed on the unfixed role and passes with it (remotedev, ansible-core 2.17.14);
`make ansible-lint` and `make ansible-yamllint` pass.

| Defect                                                                                                                                                                                                                     | Failing assertion before the fix                                                                                                             |
| -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------- |
| ClickHouse: `--check --tags init` could not report a missing database (the create task is skipped under `--check`).                                                                                                        | `init_run.stdout is search('ClickHouse would create analytics, tenants')`: `changed=0`                                                       |
| `compose_stack`: the PKI group id was not read under `--check`, so a docker-mode service with internal TLS always checked as changed.                                                                                      | `pki_run.stdout is search('changed=0 ')`: the compose file diff dropped `group_add`                                                          |
| `compose_stack`: a changed CA bundle had no check-mode report.                                                                                                                                                             | `pki_run.stdout is search('would update internal CA trust bundle at …')`: `changed=0`                                                        |
| `service_bootstrap` set `/var/lib/frameworks` to group `frameworks`; the Yugabyte and Redis roles set it to `root`, so each run undid the other's.                                                                         | `plan_state_dirs.results[0].stat.gr_name == 'root'`                                                                                          |
| Kafka: the units on a host share one install and one JMX jar, and a run restarted only its own unit: the others kept running the replaced code.                                                                            | `a new Kafka install left a unit on the code it replaced: controller MainPID 13072 -> 22997, broker MainPID 6521 -> 6521`                    |
| Kafka: a new version was extracted over the old one, so jars only the old version ships stayed on the classpath.                                                                                                           | `jars of the staged builds in libs/ … after build 3 ['molecule-build-2.jar', 'molecule-build-3.jar']`                                        |
| Kafka, MirrorMaker, VictoriaMetrics, vmagent, vmauth, vmalert, Alertmanager, node_exporter, the PostgreSQL and Redis exporters: install markers of other artifacts were never removed, so a rollback checked as converged. | `another artifact was installed last and the role left it in place: check … changed=0`                                                       |
| Redis: the exporters of all instances on a host share one binary and only the installing run restarted its exporter.                                                                                                       | `a new redis_exporter binary left an exporter on the binary it replaced: MainPIDs … ['2317', '8317', '10979'] -> ['37455', '8317', '10979']` |
| node_exporter and the PostgreSQL and Redis exporters did not notice a missing binary.                                                                                                                                      | `the binary /usr/local/bin/node_exporter was removed: check … changed=0 …; binary exists after the run: False`                               |

How the install markers work now:

- A marker's time is when the installed files last changed. A marker of another artifact that is newer than the
  current one means that artifact is on disk, so the role installs again. Markers of other artifacts are removed after
  an install; removing them reports no change, so old markers alone never cause a run.
- A Kafka unit or Redis exporter that is active and became active before its marker's time (for Kafka also before
  the JMX jar's) is restarted by its own run. One that started after it is left alone.
- An install that leaves the files as they were (the same bytes under another URL) keeps the previous marker's time
  and restarts nothing. An install that an earlier run started and did not finish counts as a change.

Read-only check on production before these fixes are applied there: on the six Kafka hosts the current pin's marker
is the newest and every Kafka, controller and MirrorMaker unit became active after its marker and JMX jar; every
other marker type has one file per host; every Redis exporter became active after its marker. The fixes reinstall
and restart nothing there. `central-eu-1` is the one host whose `/var/lib/frameworks` is in group `frameworks`; it
changes once.

Staging, read-only dry run of `release apply --version v0.3.17` with the fixed roles (`879ef143cd`): all 90 host
steps check as converged, the replica survey reports the same six chartroom replicas as before, 341 s, exit 0.

Not changed: the edge role installs Caddy, vmagent and node_exporter with the same marker pattern and no pruning, and
on a host that is both a platform host and an edge the edge role and `prometheus_stack` manage the same
node_exporter binary from two pins. Edge changes need the maintainer's consent.

## Not done

- A real `release apply` with this CLI. The dry run exercises every question and gate read; the role runs, the
  validations asked per stage and the wave gates only run for real.
- After the first change in a stage, the remaining steps of that stage whose answers the change voided ask for
  themselves one by one, as before the surveys; only the next stage asks at once again.
- The service upgrades of a release show what they would change after the confirmation prompt (the replica survey
  runs when the stage starts); the plan before the prompt lists the services, not what differs per replica.
- The edge role's install markers (Caddy, vmagent, node_exporter) are never pruned, so a rollback of those checks as
  converged; see Role fixes.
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

## Maintainer decisions

2026-11-29:

1. Validate on a converged step: "Go health probe".
2. Health-only gates: "Per wave only if changed".
3. Sequencing: "Straight to stage 2".

2026-12-04, after the review, on what should prove a service healthy on a step whose role check finds nothing to
change (replaces decision 1):

4. "Keep role validation (Recommended)".
