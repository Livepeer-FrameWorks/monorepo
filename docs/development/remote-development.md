# Remote development

The shared `remotedev` VM is for CPU- and memory-heavy compilation, unit tests, and integration
tests that are inconvenient on a laptop. It complements local development; it is not the staging
cluster and is not a deployment target.

The encrypted SSH endpoint lives in the GitOps repository at
`development/hosts.enc.yaml`. Access requires the management VPN, a per-developer key-only SSH
account, the GitOps checkout, and its SOPS age key. Privateer must not run on developer machines.

## First use

```bash
export FRAMEWORKS_GITOPS_DIR=../gitops
scripts/remote-dev.sh sync issue-123
scripts/remote-dev.sh run issue-123 pnpm runtime set node 24 -g
scripts/remote-dev.sh doctor
scripts/remote-dev.sh run issue-123 make test-cli
```

The Node runtime is installed once in the developer's isolated cache. `doctor` rejects a runtime
outside the Node 24 range required by the repository.

Every `run` first checks the host toolchain (`scripts/remote-dev-preflight.sh`), before it takes a
heavy-job slot: Git, Go at the `go` directive of `pkg/go.mod` or newer, Node 24 with pnpm, and a
Docker daemon that answers. A command that runs Molecule also needs the Molecule virtualenv in
`/srv/frameworks-dev/cache/<user>/molecule-venv` with the ansible-core series of
`ansible/requirements-ci-molecule.txt`. Only commands that request Molecule put
that virtualenv's `molecule` and `ansible*` commands first on `PATH`.
Other jobs inherit the host Ansible installation. The Yugabyte role tests
use ansible-core 2.21 in CI. To select a dedicated installation for those
tests, pass `FRAMEWORKS_ANSIBLE_PLAYBOOK` with its absolute executable path.
A failed check exits 78 and names the repair.

Use one slot per branch, and keep using it: sync it again whenever the branch changes, even
while its jobs wait or run. Do not create a slot per run; every slot is a full checkout that stays
on the host until someone deletes it. The wrapper validates slot names and maps each one to
`/srv/frameworks-dev/workspaces/<user>/<slot>/monorepo`. Sync removes stale files inside that slot
only. It transfers unpublished commit objects first, checks out the exact local HEAD, and then
mirrors tracked and untracked working-tree changes. Repository ignore rules keep local dependencies
and secrets out of the transfer. Shared Go, pnpm, and Cargo caches live outside the slots, and so
do the Ansible collections and roles: `make ansible-galaxy-install` copies them from
`/srv/frameworks-dev/cache/<user>/ansible-galaxy/<hash of the requirements files>` once one job
has fetched them, as CI restores them from its cache (`scripts/ansible-galaxy-cached.sh`).

A job never runs in the slot itself. Submission checks out the slot's commit as a Git worktree in
the job's own directory (`tree/`) and copies the slot's modified and untracked files into it, so
the job runs exactly what the slot held when it was submitted. A later sync changes neither a
queued nor a running job. The tree shares the slot's Git objects, so it costs a checkout of the
tracked files (about 350 MB and one second) and holds no dependencies or build outputs: the job
installs and builds into it from the shared Go and pnpm caches. When the job is admitted, its tree
moves to a path the slot reuses, `run-N` beside the slot's checkout
(`/srv/frameworks-dev/workspaces/<user>/<slot>/run-0` for the slot's only running job), and runs
there; `tree/` in the job directory links to it. Go keys compiled packages and test results by the
package's directory, so a new path per job rebuilt and retested every package the job touched.
A tree kept for a stack holds its run path until it goes, so a job of the same slot beside it runs
at `run-1` and starts with a cold Go cache for that path. When the job ends, by success,
failure, cancel, a preflight refusal or `--max-wait`, the tree is removed and the diagnostics in
its `.stack` directory move to the job directory as `stack/`: logs, result tables, the text files
of the runner's scenario state and a staging run's fault records, each file up to 16 MB
(`compose.log` up to 512 MB). Build outputs (`bin/`, the Mist build and its context), caches,
certificates, generated secrets and the packages, executables and media scenarios fetch into
`runner-state/` go with the tree; the job output and `status <job>` name what else was left out
(`stack-left-out` in the job directory). Measured on the host's earlier runs, a run of one or two
scenarios keeps 3-9 MB, passed or failed, and a full default run 160-215 MB; nearly all of it is
`compose.log`. The whole `.stack` of the same runs held 63-435 MB and up to 3 GB.
The files that carry over between runs stay in the slot and seed every new tree: scenario durations,
each stack slot's failed scenarios (`STACK_SCENARIOS=failed`) and the staging edge release journal.
Nothing else passes between jobs through `.stack`: the scenario reader `bootstrapdecl` is built
once per tree (a kept stack tree keeps it), and the Mist build reuses Docker's build cache. Run
`scripts/staging-rollout.sh`, whose `--resume` reads its earlier run under `.stack`, from your own
checkout. The tree of a job whose supervisor was killed
(host reboot) is removed by the next submission once no process works in it. A slot holds the
Git objects of its jobs' trees: delete a slot only when none of its jobs is queued, running or
keeping a stack.

### The queue

Every job waits in one first-in, first-out queue on the host until it is admitted. The class of a
job says what it needs:

| Class   | Needs                                                  | Default for                                                        |
| ------- | ------------------------------------------------------ | ------------------------------------------------------------------ |
| `gate`  | a whole lane; one gate at a time; never beside a stack | `verify-prepush`, `verify-schema-migrations`, `make test`/`verify` |
| `stack` | a whole lane; never beside a gate                      | `verify-stack`, `scripts/stack/...`                                |
| `job`   | a whole lane                                           | anything else                                                      |
| `short` | no lane of its own; up to two run beside the others    | nothing: pass `--class short`                                      |

There are two lanes. Give single-package tests, one scenario against a running stack
(`STACK_REUSE=1`), syncs and builds `--class short` so they do not wait for a lane. The job at the
head of the queue is admitted first. A later job passes it only where it cannot delay it: a short
job passes a head that waits for a lane or a class rule, and a lane job passes a head that a class
rule holds back (that head gets the lane of the job it waits for). Nothing passes a head that waits
for memory or disk.

```bash
scripts/remote-dev.sh queue                                   # holders, waiting jobs, ETAs
scripts/remote-dev.sh run issue-123 --class short make test-foghorn
scripts/remote-dev.sh run issue-123 --max-wait 600 make verify-prepush   # 75 if not admitted in 10 min
```

`queue` lists the running jobs with their class, lane, commit and elapsed time, every slot lock
held outside the queue with the process holding it, and the waiting jobs with what each waits
for. ETAs come from the median duration of the last 20 finished jobs of each class; they are
estimates. A queued job's output names its position and what it waits for, and `cancel` removes
it from the queue. Interactive shells are not counted; do not use them for heavy work. Prefer the
smallest Make target that exercises the change.

Take slots only through `remote-dev.sh run` or `submit`. Never take
`/srv/frameworks-dev/cache/.heavy-*.lock` or `.admission.lock` by hand, and never wrap a gate in
your own polling loop: such a job skips the disk and memory budget, the container cleanup and the
queue order, and waits behind whatever keeps starting first. The queue keeps those lock files
held for its own jobs (lane A `.heavy-1.lock`, lane B `.heavy-2.lock`, short jobs share
`.heavy-3.lock`), so older scripts that still take them see the queue's jobs as occupied slots,
and the queue counts their slots as occupied. It waits at most a few seconds per poll for
`.admission.lock` and names its holder while that lock stays taken.

### Lanes

The host's two lanes are the systemd slices `fw-lane-a.slice` (CPUs 0-11) and `fw-lane-b.slice`
(CPUs 12-23), each with `MemoryHigh=26G` and `MemoryMax=28G`, leaving about 6 GiB for sshd,
dockerd and the host (`scripts/remote-dev-lanes/`). A root account installs or removes them from a
synced slot:

```bash
sudo /srv/frameworks-dev/workspaces/<user>/<slot>/monorepo/scripts/remote-dev-install-lanes.sh
sudo /srv/frameworks-dev/workspaces/<user>/<slot>/monorepo/scripts/remote-dev-install-lanes.sh --remove
```

Once they exist, an admitted job's commands run on its lane's CPUs, and every container it starts
through `docker run` or `docker create` joins the lane's slice (`--cgroup-parent`), unless the
command chose a parent itself. A lane that runs out of memory then OOM-kills inside that lane
instead of another job's database fixtures. Jobs see their lane in `FW_LANE`, `FW_LANE_SLICE`
and `FW_LANE_CPUS`. Docker Compose talks to the Docker API directly, so a compose project joins
the lane only through `cgroup_parent: ${FW_LANE_SLICE}` in its own compose files. Without the
slices the queue still admits one job per lane, but nothing bounds a lane's CPU or memory.

### Durable jobs

`run` submits the command as a job on the host and then attaches to it. The job runs detached in
its own session, so a dropped SSH connection, a closed laptop or a killed agent shell ends only the
attach; `run` reconnects by itself and resumes the output at the byte where it stopped. Stopping a
job is explicit:

```bash
scripts/remote-dev.sh submit issue-123 make test-foghorn   # prints the job id and returns
scripts/remote-dev.sh attach <job>                         # streams the output, exits with the job's code
scripts/remote-dev.sh status                               # your recent jobs and their states
scripts/remote-dev.sh status <job>                         # one job's events and last output
scripts/remote-dev.sh cancel <job>                         # TERM to the command; its teardown runs
```

Every job keeps a directory under `/srv/frameworks-dev/cache/jobs/<user>/<job>` with its
submission facts (`meta`), an append-only `events.log` (submitted, admitted, ended with the exit
code), the append-only `output.log` whose attempts each start with a `=== attempt N ... ===`
header, and an `exit` file written last. A job runs the remote-dev scripts and the tree as they were at
submission, so a later `sync` of the slot does not change a queued or running job. Finished jobs
are kept for 14 days. Jobs read no standard input. If the host reboots or the supervisor is killed outright, the
job has no exit file: `attach` and `status` report it as `lost` (exit 70) instead of waiting.

Each job owns a private temporary directory under the developer cache and sets `TMPDIR` and
`GOTMPDIR` to it. Completion, failure and a cancel stop the command's process group before
deleting its temporary files; a hangup does not. Background children belong to that job and
stop when it ends. Keep durable diagnostics as text files in the tree's `.stack` directory,
which the job directory keeps as `stack/` (`status <job>` names it). Do not override
temporary paths with persistent ad hoc cache directories; Go, pnpm, and Cargo caches already
persist separately. Environment generation, compose verification and test selection honor the
configured shared Go cache. An uncatchable host/process kill can still require orphan cleanup.

Memory admission works from budgets per class. A running job measures what it holds every 15
seconds: the anonymous and tmpfs memory of its processes and of the containers it started (through
`docker run` or as a compose project from its tree); page cache is left out, as the kernel's
`MemAvailable` counts it as available. Each finished job records its peak in
`/srv/frameworks-dev/cache/queue/memory-history`, and a class's budget is the largest peak of its
last 20 jobs plus a quarter, at most a lane's 28 GiB and never below the class's floor: 24 GB for a
gate, 12 GB for a job, 8 GB for a stack and 6 GB for a short job. The floors come from measured
peaks (a stack held 4.0 GB, a short Go test with its database 4.5 GB) with room for memory no job
is charged for, such as a `docker build` inside dockerd. A job is admitted when
`MemAvailable` covers its own budget plus what each running job may still grow into (its budget
less what it holds now); what running jobs hold is already missing from `MemAvailable` and is not
counted again. A job that passes the head of the queue also leaves the head's budget free, so
short jobs cannot hold the head back once its lane comes free. At most two short jobs run at a
time; a short job the cap holds at the head of the queue waits for a short job, not a lane, so lane
jobs behind it start on free lanes (leaving its budget free) and short jobs keep their order. `status <job>` shows a running job's memory now and at its peak.

Admission budgets 48 GB of free workspace disk per running job, counting slots held outside the
queue (`REMOTE_DEV_MIN_FREE_GB` overrides the disk budget). The first job needs 48 GB free, a
second needs 96 GB, and a third needs 144 GB. Admissions share a lock so simultaneous starts
cannot reuse one allocation. A job short of memory or disk waits in
the queue and says so in `status` and `queue`; it starts when a running job ends or space comes free.
The budget is measured on the filesystem that holds the job trees and the slots: a queued job's
tree already occupies its space when admission measures, and the tree's builds count against the
job's own 48 GB. Check
`/srv/frameworks-dev`, not `/`: the build disk can be full while the OS disk
has space. This admission budget is not a filesystem quota for running jobs.
Use `storage <slot> --usage` to identify the actual devices and filesystem sizes;
expanding the system disk does not expand a separate build disk.

## Storage maintenance

```bash
scripts/remote-dev.sh storage issue-123
scripts/remote-dev.sh storage issue-123 --usage
scripts/remote-dev.sh storage issue-123 --apply --wait-seconds 900 --keep-workspace release-candidate
```

The first command audits cleanup candidates without deleting. `--usage` reports
filesystem capacity, workspace/cache directory sizes and Docker disk usage. It
runs a read-only audit without taking heavy-job locks, including against slots
with older scripts. Partial results and permission errors remain in the report;
directory totals and Docker's shared image layers must not be added together.
Apply reserves all three heavy-job
locks; running jobs finish normally, and queued jobs wait until maintenance ends.
Without a wait allowance, an occupied slot returns 75. Do not invoke maintenance
inside `remote-dev.sh run`, which already owns one of those locks.

Maintenance removes only ignored dependencies and generated outputs from
workspaces idle for three days; job trees are not workspaces and go with their jobs. Process working directories, container bind mounts,
the invoking workspace and explicit `--keep-workspace` names protect a workspace.
Source, Git history, `.stack` evidence and native install archives are retained.
New runs update `.stack/last-job` for the retention check.

The shared Go build cache is trimmed oldest first to 16 GB, and Docker's own
garbage collector bounds build cache at 20 GB while targeting 50 GB free and
reserving 8 GB of build cache. Docker retains records in use. Maintenance does not
remove containers, volumes or release images. `--keep-days`, `--go-cache-gb`,
`--docker-cache-gb` and `--min-free-gb` set these limits. Each apply stores a JSON
receipt with the selected outputs and actual free space under
`/srv/frameworks-dev/cache/<user>/storage-maintenance/`.

## Common commands

```bash
# Refresh an existing slot with local tracked/untracked changes
scripts/remote-dev.sh sync issue-123

# Run an argv-safe command without an interactive shell
scripts/remote-dev.sh run issue-123 make test-foghorn

# Open a login shell in the slot
scripts/remote-dev.sh shell issue-123

# Print the endpoint and remote path for editor setup
scripts/remote-dev.sh path issue-123
scripts/remote-dev.sh ssh-config
```

For VS Code Remote - SSH, add the printed SSH stanza to `~/.ssh/config`, connect to
`frameworks-remotedev`, and open the path returned by `path`. Do not run a publicly exposed
code-server: the SSH tunnel is the editor transport.

## Production-shaped stack before staging

`make verify-stack` brings up two media cells with two Foghorn replicas each, the edge bundle
(Caddy, MistServer and Helmsman), offchain Livepeer, a webhook receiver and Mailpit, runs the
scenarios in `scripts/stack/scenarios/`, and checks every container log for defect signatures. It
exercises placement, Livepeer live and VOD, recording, clips, cross-cell playback, the API and
SDKs, node lifecycle, reconnects, control-plane replicas and edge outages end to end. A run covers
the scenarios the change can affect; the full default set runs once on the combined commit before a
push, not per change. It is too heavy for a laptop and is not a CI
job; run it on a slot:

```bash
scripts/remote-dev.sh sync stack-1
scripts/remote-dev.sh run stack-1 bash -lc 'STACK_SLOT=1 MIST_SOURCE_DIR=/srv/frameworks-dev/workspaces/$USER/mist-next make verify-stack'
```

The two cells have staging's topology. Each is a platform cell with its own
Foghorn pair and one platform-official media cluster that every customer the
platform tier admits may ingest to and play from:

| Cell              | Foghorns                   | Platform media cluster | Edge (node)            |
| ----------------- | -------------------------- | ---------------------- | ---------------------- |
| `central-primary` | `foghorn`, `foghorn-2`     | `demo-media`           | `edge` (edge-node-1)   |
| `us-primary`      | `foghorn-b`, `foghorn-b-2` | `demo-media-us`        | `edge-b` (edge-node-b) |

Each offchain orchestrator keeps its two-CPU quota. Orchestrator B has a 2 GiB
memory limit; orchestrator A, which transcodes scenario 66's UHD ladder, has
4 GiB: that ladder's segments need about 3.3 GiB with the preceding QHD session
still warm, and 2 GiB left it at its limit or OOM-killed.
Its launcher also narrows process affinity to that CPU budget: FFmpeg sizes
native worker pools from the available CPU set, which otherwise still exposes
every host core under a CPU time quota. The launcher replaces itself with
Livepeer, preserving PID 1 and signal delivery. Scenario 66 checks actual QHD/4K
processing and rejects an OOM, restart or local fallback.

Scenarios address them as `CELL_A_CLUSTER` and `CELL_B_CLUSTER`
(`scripts/stack/endpoints.sh`). Bring-up fails when a cell has no platform
media cluster with an enrolled edge that the `stack-qa` customer is entitled
to. The demo tenant's private cluster `demo-selfhosted` is also seeded in
`us-primary` and served by its Foghorns, but has no edge in the stack: scenario
51 exercises private clusters on a cluster and edge it creates itself, and
`make verify-two-cell-media` runs `demo-selfhosted`'s own edge (`edge-private`,
compose profile `selfhosted`).

- Without `STACK_SCENARIOS` the run takes the scenarios the change since the merge base with
  `master` can affect, always with the `smoke` set, and prints the paths that selected them.
  `scripts/stack/affected.tsv` maps paths to scenarios; a path it does not map selects every default
  scenario and is named. With no change, and on staging, the run takes every default scenario.
  `python3 scripts/stack/tags.py affected scripts/stack/scenarios` prints the selection alone.
- `STACK_SCENARIOS` selects `default` (the full default set), `smoke`, `failed` (what the slot's last
  run failed; every job tree starts with its slot's last failed lists and scheduling durations), `manual` (long outage and load scenarios, which no change selects by itself), `all`,
  `affected:<base>`, or numbers such as `01,04`.
- `STACK_REPEAT=N` runs each selected scenario N times, recording every attempt and its own log
  verdict. Use it to reproduce intermittent races; a failed attempt stays failed.
- `MIST_SOURCE_DIR=<checkout>` builds MistServer from a local fork instead of the pinned release.
  The pinned archive may lag the Mist version under test; always record the Mist commit for a
  release candidate run.
- `STACK_KEEP=1` leaves the slot running for inspection; `STACK_REUSE=1` runs scenarios against a
  slot that is already up. `make stack-down` removes its containers, volumes and slot-owned build
  images; an edge image still referenced by a container is retained. A stack runs from its job's
  tree (compose's working directory and every bind mount point there), so a job whose stack is
  still up when it ends keeps its tree, and says so. The next job of the same slot whose command
  uses a stack (`verify-stack`, `stack-up`, `stack-down`, `scripts/stack/`, `STACK_REUSE=1`) runs in
  that kept tree, brought to its own submitted state first, just as such a job used to run in the
  slot after a sync. The job that ends with no stack up from the tree (a run without
  `STACK_KEEP`, or `make stack-down`) removes it; so does the next submission once the stack is
  gone by other means.
- `STACK_SLOT=N` runs independent slots side by side on the same host. A slot number belongs to
  one workspace at a time on the host's Docker engine: `make verify-stack`, `make stack-up`, and
  `make stack-down` from another workspace refuse a slot that is up or coming up elsewhere and name
  the workspace holding it; for a stack a job brought up, that is the job's tree
  (`/srv/frameworks-dev/workspaces/<user>/<slot>/run-N`). Pick a different `STACK_SLOT`, or free it from that workspace.

`make verify-mist-vod-idle` checks the first HLS segment across VOD input idle
shutdown. Set `MIST_CONTRACT_IMAGE` to the immutable Mist image under test and
`MEDIA_TOOLS_IMAGE` to an image with ffmpeg/libx264 for its generated clip. The
contract includes a bounded process-scheduling barrier and verifies a fresh input
generation after idle. Each case makes one first-segment request. For a retained
clip, `MIST_IDLE_SOURCE_FILE` accepts its MKV path with a matching `.dtsh` sidecar.

The manual Mist processing stress wrapper repeats the ten-clip scenario against
the real stack under bounded CPU load. It checks each repetition's logs as well
as the final log window:

```bash
scripts/remote-dev.sh run stack-1 bash -lc 'STACK_SLOT=1 STACK_REUSE=1 STACK_KEEP=1 MIST_STRESS_RUNS=4 scripts/stack/mist-stress.sh'
```

`MIST_STRESS_RUNS` defaults to 4 and `MIST_STRESS_CPU_WORKERS` to 2. Pass
`MIST_SOURCE_DIR` when bringing up a fresh slot; for `STACK_REUSE=1`, the
existing slot's Mist build is used. A failed stack run keeps its compose logs and
scenario state in the job directory, `/srv/frameworks-dev/cache/jobs/<user>/<job>/stack/slot-N/`
(`compose.log`, `runner-state/`, `scenario-logs/`), for diagnosis.

Default scenario 48 provisions two system-owned managed executable inputs with
expiring cluster-access grants. In both directions it opens the public playback
alias directly on the remote edge, restarts that edge's MistServer, waits for
the old replica pull to clear, and reopens the same alias without `/play`.
Both plays must return TS bytes and reopening must use a new physical attempt.
The fixtures are removed afterward. It runs only on the isolated stack.

Scenario 27 uses real API traffic, Periscope reports, operator billing commands,
and billing PDF downloads. Its stack-only Go driver expires the disposable
tenant's returned prepaid phase at the last closed metering window, calls
Purser's production finalizer twice at the following UTC midnight, and checks
one statement and a full calendar month of advancement. Issued documents, usage timestamps, service
clocks, and other tenants' metering remain intact. `make verify-stack` builds
the driver with `make build-stack-billing-runner`; it is never part of Purser.

Manual scenario 29 stalls two response-header attempts for one clip's sprite
PUT while the transparent S3 proxy forwards sibling files to the real store.
It checks sibling completion, a successful retry within 30 seconds, thumbnail
publication, and playback. `make verify-stack-fixtures` checks proxy forwarding
and fault isolation. The fault is cleared on scenario exit.

Default scenario 36 arms the same proxy's expiry fixture for one cross-cell
VOD: every presigned GET of it signed before the arming second answers 403
"Request has expired", as S3 does past `X-Amz-Expires`. The cell-B edge then
has to re-resolve the resolution it cached on the first play and answer
Mist's source HEAD with 200. The fixture is cleared on scenario exit.

Default scenario 38 arms the proxy's stall fixture for one cross-cell VOD: the
first ranged media read stops after 64 KiB and holds the connection. The cell-B
relay has to resume from inside the stalled range before Mist's 5 second read
timeout, so edge B never logs `Timeout while retrieving` and every variant
plays the full duration.

Manual scenario 09 stages an edge release inside the stack. It packs edge A's
image-baked Helmsman binary and Mist tree as release artifacts under new
version labels and serves them from the runner. It then writes the release and
cell A's release target into Quartermaster's catalog tables. While a stream is
live, it asserts that `foghorn.node_components` reaches both target versions,
that the update ends idle with the node in normal mode, and that the stream
keeps its publisher, ingest generation and media. Cleanup removes the target
and restores the edge's image-seeded version labels.

The stack's edges are reached the way production edges are. A Navigator
double (`scripts/stack/navigator`) issues each media cluster's wildcard
certificate, signed by the slot's stack CA. Foghorn seeds it to the cluster's
edges, and their Helmsman renders the production Caddyfile around it: every
HTTP(S) viewer and publisher path (`/view/*` playback, WHIP/WHEP, Matroska
push, the peer artifact relay) goes through the edge's own Caddy on 443 at
its node domain, for example
`https://edge-node-1.demo-media.frameworks.network/view`. Foghorn's edge
control listener serves the same certificates, so each edge dials its cell
over TLS by the dotted control name (`foghorn.demo-media.frameworks.network:18029`),
which resolves to every Foghorn instance of the cell. The edges, the Foghorns
and the runner trust the stack CA. Scenario 30 asserts registration over that
name, failover when the holding instance is killed, and that the connection
and a live stream survive. Scenario 88 publishes through an edge's Caddy
right after deleting a VOD that viewers held keep-alive connections to.

Default scenarios 47 and 51 run the same stream lifecycle on two kinds of
capacity. Each stream flow sets a placement policy through the user-facing
review/apply requests that restricts publishing and viewing to the tested
capacity class. The checks require the expected node and cluster in a durable
active ingest session, real HLS segments, a connected publisher and session
cleanup after disconnect. The RTMP flow enables DVR, decodes twenty seconds of
HLS as a viewer, exports a clip, and replays both the clip and the finalized
DVR chapter through every replica. The tenant's own webhook endpoint must
receive validly signed stream, recording and clip lifecycle events for these
exact objects. Final analytics must match the admitted node/cluster and the
stream start/end events and contain ingest bytes. The accounting end follows
publisher disconnect because Mist drains its live buffer before `STREAM_END`.
Tenant GraphQL analytics must report nonzero viewer sessions, hours and egress.
Both ended streams must also pass runtime accounting after the ledger cursor
has processed their final sessions; an unprocessed stream cannot count as a
pass. Each scenario allows fifteen minutes for the normal five-minute workers
and two-minute settlement lag, without forcing ledger refreshes, and ends with
a sweep under the tenant's own credentials. Neither uses a billing grant, a
cluster-health override or a synthetic publisher trigger.

Scenario 47 publishes RTMP and SRT on platform capacity and checks that
streaming leaves the tenant's plan unchanged. It is declared `# tenant: qa`, so
it runs as the QA customer in both modes: on the stack as `stack-qa`
(`qa@stack.test` in `scripts/stack/bootstrap.yaml`, signed in by
`scripts/stack/stack-qa-tenant.sh`), on staging (`staging: safe`) as the
cluster's declared QA customer (`scripts/stack/test-tenant.sh`). Every
`# tenant: qa` scenario runs this way; `# tenant: test` scenarios run as the
wallet test tenant on staging and as the demo tenant on the stack, which
declares no test tenant.

Scenario 51 is stack-only (`staging: unsafe`): it signs up and verifies a new
Free tenant, checks that the signup is admitted on platform capacity, then
creates a private cluster through the tenant API, starts an independent edge
from the stack's edge image and enrolls it with the returned token. RTMP and
SRT then run the full flow on that private edge. Private playback runs through
every Foghorn replica in both cells and requires the redirect, each HLS
manifest and the media bytes to stay on the private edge. This exercises the
unchanged Free entitlements. The stack's loopback-Mist HTTP adapter supplies
playback transport; public DNS and Navigator certificate issuance remain
outside this scenario. As in stack bring-up, the newly enrolled Helmsman
reconnects after persisting ConfigSeed because the stack cannot probe a public
edge TLS hostname. Its identity and configuration remain intact. Enrollment
allows Foghorn's existing five-minute served-cluster assignment refresh and the
edge's retry backoff to converge before checking readiness.

Scenarios 04 and 05 cover additional DVR and clip behavior on the demo tenant,
and scenario 27 covers billing phase switches. These checks do not establish a
complete end-to-end matrix of custom entitlement overrides and their expiry
across media paths. Public webhooks report stream and artifact lifecycle
events; periodic stream statistics are read through analytics rather than a
stats webhook event.

## Requested post-rollout staging smoke

Staging is verified with the same scenarios, sweep and log check as the stack.
After the maintainer requests staging verification, run from an operator
checkout on the private network with the GitOps checkout beside it:

```bash
STACK_TARGET=staging make verify-stack
```

Nothing else is configured by hand. `scripts/stack/verify-target.sh` builds the
CLI from source and runs `frameworks --context staging cluster stack-target`,
which derives the run's target from the cluster manifest, its edge manifest,
the bootstrap overlay and their SOPS files: the public Bridge and per-cell
Foghorn endpoints, each cell's edge, the service-to-host-and-unit map for
journal reads, and how each database and ClickHouse is read over SSH (with the
owning service's credentials, read-only, never copied off the host). The run
then logs in as the bootstrap overlay's platform operator, mints a one-day API
token for its own test streams, serves the webhook receiver for the run from
the development host (Bosun on staging reaches it), and on exit, after the
sweep, deletes every stream, VOD and clip it created, its webhook endpoint,
stops the receiver and revokes the token. A run that was killed before that
leaves them behind; the next run revokes its idle stack token, deletes its
webhook endpoint and its `stack-` named objects before starting, and refuses
to start while another run's token was used in the last 15 minutes.

Every scenario's header declares what it is on staging:

- `# staging: safe` runs first, on the shared workers.
- `# staging: disruptive, <what it disrupts and what restores it>` stops,
  pauses, cuts or loads something. These run after the safe ones, strictly one
  at a time (`scripts/stack/run-disruptive.sh`).
- `# staging: unsafe, <what is missing there or what harm it would do>` never
  runs there; naming one refuses the run before anything touches the cluster.

`STACK_DISRUPTIVE=0` selects only the safe ones.

Scenarios with `# staging-needs: mailbox` sign up new accounts and read their
mail. They need `STACK_MAIL_MODE=imap`, `STACK_TEST_EMAIL_BASE`,
`STACK_SMTP_PORT` and `STACK_MAIL_IMAP_HOST`, `_USER` and `_PASSWORD` in a
`STACK_ENDPOINTS_FILE`. Without them a default run lists these scenarios as
`SKIPPED`, and a run that names one reports it `BLOCKED`. Each one closes the
tenants it signed up when it ends.

The manual scenarios 09, 77 and 100 roll cell A's edge through its own release
target to the previous stable release and back (`edge_release_staging.sh`).
They keep the target as they found it, paused or not, in
`.stack/staging-edge-release-open.json` until it is back. While that record
differs from the live targets, no disruptive scenario starts and the health
gate prints the commands that put them back.

Disruptive scenarios run only on the staging cluster itself.
`scripts/stack/staging_guard.py` reads the selected cluster manifest (its path,
profile, registry owner and root domain), the endpoints, the service map and
the CLI context, and refuses anything that is not staging, whatever the
environment says. The run asks it before it starts, and every function that
stops a unit or sets a firewall rule asks it again.

Before the first disruptive scenario and after each one a health gate must
pass: every service and edge unit is running, no fault rules or timers are left
on any host, the public endpoints answer, services and edges run their release,
and the edge release targets are as they were at the start. If something stays
broken the run stops there and prints what it is with the command that repairs
it (also in `disruptive-stopped` in the evidence directory); the scenarios that
did not run count as blocked.

Every fault that has to be lifted is recorded in the evidence directory
(`faults/`) and gets a dead-man restore on its host before it is caused: a
transient systemd timer, `fw-stack-deadman-<fault>.timer`, that lifts it after
15 minutes (a longer scenario sets its own time) even if the runner or its SSH
connection is gone. The normal restore disarms the timer. Firewall faults never
cover the runner's SSH port or the mesh tunnel's carrier. After a killed run:

```bash
bash scripts/stack/run-disruptive.sh restore .stack/staging-<run>/faults
```

For a run that ran as a remotedev job, the fault records are in its job directory:
`/srv/frameworks-dev/cache/jobs/<user>/<job>/stack/staging-<run>/faults`.

The run records `cluster status --evidence` and `cluster edges rollout status
--evidence` before and after the scenarios, and `scripts/stack/deployment_evidence.py`
judges them. A run refuses to start (exit 2) while the deployment is still
rolling out: a service runs mixed versions or another version than the release
declares, the edges have not converged, or an edge cluster targets another
release than the platform. The CLI checks each edge component against the
version pinned by the target release. A stable release can reuse the Helmsman
binary from a release candidate. A run whose deployed versions or executables differ
between the two snapshots fails: its 503s, restarts and log lines belong to the
rollout, not to either release.

On staging the log check over the safe scenarios also fails on any service line
logged at error level, since none of them causes one on purpose. The disruptive
scenarios' own window is checked without that rule. The sweep
reads the doctor (`cluster doctor --deep`, including the Kafka quorum and host
crash checks), the analytics, API, artifact and DVR invariants, and lists both
edges' storage for files of artifacts deleted during the run.

Optional overrides: `STACK_TARGET_CLUSTER` (default `staging`),
`FRAMEWORKS_GITOPS_DIR` (default `../gitops`), `STACK_CLI_CONTEXT` (default
`staging`), `WEBHOOK_RECEIVER_URL` for another receiver, and
`STACK_ENDPOINTS_FILE`, sourced after the derived target. `STACK_SCENARIOS`
(unset: every default scenario) and `STACK_REPEAT` mean the same in both target modes. Evidence stays under
`.stack/staging-...`; the runner returns 1 for a failed assertion or log line
and 2 for a blocked check. A blocked check is not a green staging result. Do
not run this target before a requested rollout verification.

## Security boundary

- No public DNS record, IPv4 port forward, or unsolicited WAN IPv6 is allowed.
- Split DNS for `remotedev.dev.frameworks.network` must resolve only on the management VPN/LAN.
- SSH password authentication is disabled; developers do not share Unix accounts.
- Normal builds use Docker-group access and do not need passwordless sudo.
- A developer SOPS key can reveal deployment material. Distribute and revoke it as a privileged
  operator credential, not as a substitute for an SSH key.
