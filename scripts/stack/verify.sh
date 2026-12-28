#!/usr/bin/env bash
# One command for "is the monorepo still working end to end": brings up a
# production-shaped stack slot, runs the scenarios inside it, checks every
# container's logs for defect signatures, and tears the slot down.
#
#   STACK_SLOT=N            slot (default 1)
#   STACK_SCENARIOS=...     affected[:<base>] (when unset) | default | manual | all |
#                           failed | smoke | 01,04,... (scenarios/list.sh);
#                           affected: what the change since master can affect
#                           (tags.py says why), or default when there is none;
#                           a staging run without it takes default;
#                           failed: the scenarios this slot's last run failed
#                           ($STACK_STATE_DIR/failed-scenarios.txt), usually
#                           with STACK_REUSE=1 (make verify-stack-rerun)
#   MIST_SOURCE_DIR=<dir>   build MistServer from a local checkout
#   STACK_KEEP=1            leave the slot running afterwards (for debugging);
#                           on-failure keeps it only when the run failed
#   STACK_REUSE=1           run against an already-up slot instead of up.sh;
#                           refused when a service of the slot is down
#   STACK_RERUN_FAILED=0    do not run a failed scenario a second time; by
#                           default it runs once more after the others, and one
#                           that passes then is reported FLAKY: the run still fails
#   STACK_WORKERS=N         workers for the "concurrency: parallel" scenarios
#                           (schedule.py), 1 to 4, default 3; 1 runs every
#                           scenario alone. Exclusive scenarios always run alone,
#                           after the parallel ones. Each worker runs its
#                           "tenant: qa" scenarios as its own QA customer
#   STACK_LOAD_MAX=P        hold the next parallel start while the host CPU is
#                           busier than P percent (default 60, Linux hosts)
#   STACK_REPEAT=N          repeat each selected scenario N times (default 1)
#   STACK_DVR_WINDOW_SECONDS=N  the demo tier's DVR window, the length of the
#                           window-sized chapters scenarios record (default 120)
#   STACK_SWEEP=0           skip the post-run invariant sweep (sweep.sh)
#   <knob>=...              a scenario's own ${NAME:-default} knob, such as
#                           scenario 94's HEVC_PATHS, reaches it in stack-runner
#
# Scenarios declared "# tenant: qa" run as the stack's QA customer (stack-qa in
# bootstrap.yaml), as they run as the QA customer on a deployed target
# (stack-qa-tenant.sh, test-tenant.sh); the others as the demo tenant.
#
# Exit status: 0 all passed; 1 a scenario or the log check failed; 2 nothing
# failed but a scenario was BLOCKED (the stack lacked something it needs).
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
if [ "${STACK_TARGET:-stack}" = staging ]; then
  # Make returns 2 for any failed recipe. Preserve the runner's verdict for
  # staging-rollout when the caller provides an evidence directory.
  bash "$here/verify-target.sh"
  rc=$?
  if [ -n "${STACK_STATE_DIR:-}" ] && [ -d "$STACK_STATE_DIR" ]; then
    printf '%s\n' "$rc" >"$STACK_STATE_DIR/runner.exit" || exit 1
  fi
  exit "$rc"
fi
# shellcheck source=scripts/stack/common.sh
. "$here/common.sh"
# shellcheck source=scripts/stack/scenario-knobs.sh
. "$here/scenario-knobs.sh"
cd "$stack_repo_root" || exit 1
# Another checkout's stack in this slot is neither reused nor torn down.
stack_require_slot || exit 1

# The change is read from this checkout's git, which stack-runner lacks, and
# before the bring-up builds anything in it.
selection=${STACK_SCENARIOS:-affected}
case "$selection" in
  affected | affected:*)
    base=${selection#affected}
    if selection=$(python3 "$here/tags.py" affected "$here/scenarios" ${base:+"${base#:}"}); then
      echo "running scenarios $selection"
    elif [ -z "${STACK_SCENARIOS:-}" ]; then
      echo "the change since master is unreadable: running every default scenario"
      selection=default
    else
      exit 1
    fi
    ;;
esac

teardown() {
  local rc=$?
  # up.sh refused because another checkout claimed the slot meanwhile; its
  # stack is not this run's evidence.
  [ -z "$(stack_slot_foreign_owner)" ] || return 0
  # Keep the evidence of a failed run: containers are about to go away.
  if [ "$rc" -ne 0 ]; then
    stack_compose logs --no-color --timestamps >"$STACK_STATE_DIR/compose.log" 2>&1 || true
    echo "compose logs of the failed run: $STACK_STATE_DIR/compose.log"
    # The scenarios' own evidence (per-upload logs, stats) lives in stack-runner's
    # state directory; rendered media sources are left out.
    rm -rf "$STACK_STATE_DIR/runner-state" && mkdir -p "$STACK_STATE_DIR/runner-state"
    stack_compose exec -T stack-runner tar -C /tmp/fw-stack --exclude='*.mp4' --exclude='*.mkv' --exclude='*.ts' -cf - . 2>/dev/null |
      tar -C "$STACK_STATE_DIR/runner-state" -xf - 2>/dev/null || true
    echo "scenario state of the failed run: $STACK_STATE_DIR/runner-state"
  fi
  if [ "${STACK_KEEP:-}" = 1 ] || { [ "${STACK_KEEP:-}" = on-failure ] && [ "$rc" -ne 0 ]; }; then
    echo "STACK_KEEP=${STACK_KEEP}: slot $STACK_SLOT left running (scripts/stack/down.sh removes it;" \
      "make verify-stack-rerun reruns the failed scenarios on it)"
  else
    bash "$here/down.sh" >/dev/null 2>&1 || true
  fi
}

# A fresh slot's whole log is this run, bring-up included; a reused slot is
# checked from now on only.
logs_since=""
if [ "${STACK_REUSE:-}" = 1 ] && [ -f "$STACK_STATE_DIR/ready" ]; then
  echo "reusing slot $STACK_SLOT (ready since $(cat "$STACK_STATE_DIR/ready"))"
  # A scenario of the kept run may have left a service stopped or crashed; a
  # rerun on that slot would read as product failures elsewhere.
  down_services="$(stack_unsettled_services; stack_missing_services | sed 's/$/ not running/')"
  if [ -n "$down_services" ]; then
    printf 'refusing to reuse slot %s: services not running and healthy:\n%s\n' "$STACK_SLOT" "$down_services" >&2
    echo 'a fresh run (without STACK_REUSE) is needed' >&2
    exit 1
  fi
  logs_since="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
else
  trap teardown EXIT
  # A fresh run starts from an empty slot: volumes a kept run left behind were
  # initialized with that run's generated secrets.
  bash "$here/down.sh" || exit 1
  rm -f "$ENV_FILE"
  bash "$here/up.sh" || exit 1
fi

# The TS SDK smoke in stack-runner imports npm_api's built dist from the
# mounted checkout, and scenario 62's browser the stack fixture package's
# Playwright and hls.js.
# shellcheck source=scripts/stack/sdk-prereqs.sh
. "$here/sdk-prereqs.sh"
install_stack_browser_deps "$stack_repo_root" ||
  echo "WARN: the stack browser fixture's install failed; scenario 62 will fail"
build_npm_api_dist "$stack_repo_root"

scenarios=()
while IFS= read -r path; do
  [ -n "$path" ] && scenarios+=("$path")
done < <(stack_compose exec -T -e STACK_SCENARIOS="$selection" \
  -e STACK_FAILED_FILE="/repo/.stack/slot-$STACK_SLOT/failed-scenarios.txt" stack-runner \
  bash /repo/scripts/stack/scenarios/list.sh)
[ "${#scenarios[@]}" -gt 0 ] || { echo "no scenarios selected (STACK_SCENARIOS=${STACK_SCENARIOS:-affected})"; exit 1; }
# shellcheck source=scripts/stack/needs_cli.sh
. "$stack_repo_root/scripts/stack/needs_cli.sh"
cli_scenarios=0
for path in "${scenarios[@]}"; do
  stack_scenario_needs_cli "$stack_repo_root/${path#/repo/}" && cli_scenarios=1
done
if [ "$cli_scenarios" = 1 ]; then
  echo 'building the operator CLI for the selected stack scenarios'
  make build-bin-cli || exit 1
fi
if grep -Eq '/(27|54)-' <<<"$(printf '%s\n' "${scenarios[@]}")"; then
  make build-stack-billing-runner || exit 1
fi
if grep -Eq '/57-' <<<"$(printf '%s\n' "${scenarios[@]}")"; then
  make build-stack-walletsign || exit 1
fi
workers=${STACK_WORKERS:-3}
case "$workers" in
  1 | 2 | 3 | 4) ;;
  *) echo "STACK_WORKERS must be 1 to 4, one per QA customer bootstrap.yaml declares" >&2; exit 1 ;;
esac
repeat=${STACK_REPEAT:-1}
case "$repeat" in
  '' | *[!0-9]*) echo "STACK_REPEAT must be an integer from 1 to 100" >&2; exit 1 ;;
esac
if [ "$repeat" -lt 1 ] || [ "$repeat" -gt 100 ]; then
  echo "STACK_REPEAT must be an integer from 1 to 100" >&2
  exit 1
fi

# A service container that exited with an error or was OOM-killed breaks the
# scenarios that route through it, which would otherwise read as a product
# failure elsewhere. One-shot services exit 0 and are not listed.
dead_containers() {
  local id
  for id in $(stack_compose ps -a -q 2>/dev/null); do
    docker inspect -f '{{.Name}} {{.State.Status}} exit={{.State.ExitCode}} oom={{.State.OOMKilled}}' "$id" 2>/dev/null
  done | awk '$2 != "running" && ($3 != "exit=0" || $4 == "oom=true") { sub(/^\//, "", $1); print }'
}

failed=0 blocked=0
summary=()
# shellcheck source=scripts/stack/test-tenant.sh
. "$here/test-tenant.sh"
qa_tenant=0
for path in "${scenarios[@]}"; do
  scenario_needs_qa_tenant "$stack_repo_root/${path#/repo/}" && qa_tenant=1
done
# The runner reads the fixture's declaration with a reader built here, where
# the Go module cache lives; the slot directory is mounted at the same path.
qa_decl="$STACK_STATE_DIR/bin/bootstrapdecl"
if [ "$qa_tenant" = 1 ]; then
  printf '
==== QA tenant sign-in ====
'
  rm -f "$qa_decl"
  if ! STACK_REPO="$stack_repo_root" STACK_BOOTSTRAPDECL="$qa_decl" TENANT_DECLARATION_RENDERED=1 \
    tenant_declaration "$here/bootstrap.yaml" stack-qa >/dev/null; then
    echo "WARN: the stack fixture's QA declaration is unreadable; QA tenant scenarios will report BLOCKED" >&2
  fi
  # Each scheduler worker runs its QA scenarios as its own customer.
  for worker in $(seq 1 "$workers"); do
    stack_compose exec -T -e STACK_WORKER="$worker" -e STACK_BOOTSTRAPDECL="/repo/.stack/slot-$STACK_SLOT/bin/bootstrapdecl" stack-runner \
      bash /repo/scripts/stack/stack-qa-tenant.sh login ||
      echo "WARN: QA tenant sign-in of worker $worker failed; its QA tenant scenarios will report BLOCKED" >&2
  done
fi
# The sweep checks every entity created from here on, attributes each to the
# scenario whose window it falls in, and counts container restarts against
# what the containers had before the scenarios.
run_since=$(date +%s)
sweep_windows="$STACK_STATE_DIR/sweep-scenarios.tsv"
sweep_baseline="$STACK_STATE_DIR/sweep-restarts.txt"
: >"$sweep_windows"
# Docker keeps a container's OOMKilled flag until it restarts; where it is set
# already (a kept slot), the cgroup's oom_kill count tells the sweep whether
# the scenarios added a kill.
for id in $(stack_compose ps -a -q 2>/dev/null); do
  read -r svc restarts oom < <(docker inspect -f '{{index .Config.Labels "com.docker.compose.service"}} {{.RestartCount}} {{.State.OOMKilled}}' "$id" 2>/dev/null) || continue
  kills=-
  if [ "$oom" = true ]; then
    kills=$(docker exec "$id" cat /sys/fs/cgroup/memory.events 2>/dev/null | awk '$1 == "oom_kill" { print $2 }')
  fi
  echo "$svc $restarts $oom ${kills:--}"
done >"$sweep_baseline"
dead="$(dead_containers)"
if [ -n "$dead" ]; then
  printf 'containers down before the scenarios:\n%s\n' "$dead"
  summary+=("FAIL     containers down before the scenarios")
  failed=1
fi
runner_env="$STACK_STATE_DIR/runner-env.txt"
stack_compose exec -T stack-runner env | sed 's/=.*//' >"$runner_env"
export STACK_RUN_SINCE=$run_since STACK_RUNNER_ENV_FILE=$runner_env
results="$STACK_STATE_DIR/scenario-results.tsv"
: >"$results"
rm -f "$STACK_STATE_DIR"/sweep-scenarios-w*.tsv
# summarize <label> <scenario exit status> <logs 1|0>: the scenario's summary
# lines; a failure records its path in failed_paths.
summarize() {
  case "$2" in
    0) summary+=("PASS     $1") ;;
    2) summary+=("BLOCKED  $1"); blocked=1 ;;
    '') summary+=("FAIL     $1 (no result)"); failed=1 ;;
    *) summary+=("FAIL     $1 (exit $2)"); failed=1 ;;
  esac
  if [ "$3" = 1 ]; then
    summary+=("PASS     $1 logs")
  else
    summary+=("FAIL     $1 logs")
    failed=1
  fi
}
# schedule.py runs the "concurrency: parallel" scenarios on $workers workers
# (phase A), then the exclusive ones alone (phase B); run-one.sh runs each.
jobs="$STACK_STATE_DIR/scenario-jobs.tsv"
for path in "${scenarios[@]}"; do
  name="$(basename "$path" .sh)"
  for iteration in $(seq 1 "$repeat"); do
    printf '%s (%s/%s)\t%s\n' "$name" "$iteration" "$repeat" "$stack_repo_root/${path#/repo/}"
  done
done >"$jobs"
load_max=()
# The edges report the host's CPU (/proc/stat), and Foghorn refuses a node at
# 100 %: phase A holds a start while the host is busier than this.
[ -r /proc/stat ] && load_max=(--load-max "${STACK_LOAD_MAX:-60}")
phases="$STACK_STATE_DIR/scenario-phases.tsv"
python3 "$here/schedule.py" --jobs "$jobs" --workers "$workers" --durations "$stack_repo_root/.stack/scenario-durations.tsv" \
  --phases "$phases" --logs "$STACK_STATE_DIR/scenario-logs" ${load_max[@]+"${load_max[@]}"} -- \
  bash "$here/run-one.sh"
# A scenario that failed is recorded for STACK_SCENARIOS=failed and, unless
# STACK_RERUN_FAILED=0, runs once more alone after the others. Passing then
# marks it FLAKY, never PASS: the run still fails, and the failure stays in
# the record.
failed_paths=()
while IFS=$'\t' read -r label file; do
  path="/repo/${file#"$stack_repo_root"/}"
  row=$(awk -F'\t' -v l="$label" '$1 == l { print $3 "\t" $4 }' "$results" | tail -1)
  summarize "$label" "${row%%$'\t'*}" "${row##*$'\t'}"
  if [ "${row##*$'\t'}" != 1 ] || { [ "${row%%$'\t'*}" != 0 ] && [ "${row%%$'\t'*}" != 2 ]; }; then
    case " ${failed_paths[*]-} " in *" $path "*) ;; *) failed_paths+=("$path") ;; esac
  fi
done <"$jobs"
if [ "${STACK_RERUN_FAILED:-1}" != 0 ]; then
  for path in ${failed_paths[@]+"${failed_paths[@]}"}; do
    label="$(basename "$path" .sh) (rerun after a failure)"
    bash "$here/run-one.sh" 1 "$label" "$path"
    row=$(awk -F'\t' -v l="$label" '$1 == l { print $3 "\t" $4 }' "$results" | tail -1)
    if [ "${row%%$'\t'*}" = 0 ] && [ "${row##*$'\t'}" = 1 ]; then
      summary+=("FLAKY    $label: failed, then passed; the run still fails")
    else
      summary+=("FAIL     $label: failed again (exit ${row%%$'\t'*}, logs $([ "${row##*$'\t'}" = 1 ] && echo ok || echo failed))")
    fi
  done
fi
for path in ${failed_paths[@]+"${failed_paths[@]}"}; do
  name="$(basename "$path")"
  echo "${name%%-*}"
done >"$STACK_STATE_DIR/failed-scenarios.txt"

# Scenarios side by side share the host's CPU, which the edges report: a
# placement Foghorn refused for capacity then is the gate's load, not a
# product failure, and the run is not evidence either way.
read -r _ phase_a_start phase_a_end phase_a_workers < <(grep '^A' "$phases" 2>/dev/null) || phase_a_workers=0
peak_cpu=$(awk '$1 == "peak_cpu" { print $2 }' "$phases" 2>/dev/null)
if [ "${phase_a_workers:-0}" -gt 1 ]; then
  utc() { python3 -c 'import sys, time; print(time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(int(sys.argv[1]))))' "$1"; }
  refusals=$(for svc in $(stack_compose ps --services 2>/dev/null | grep '^foghorn'); do
    stack_compose logs --no-color --since "$(utc "$phase_a_start")" --until "$(utc $((phase_a_end + 1)))" "$svc" 2>/dev/null
  done | grep -iE 'capacity[_ ]exhausted' | grep -civ 'delivery capacity')
  printf '\nphase A: %s workers, %ss, host CPU peak %s%%, %s capacity refusals\n' \
    "$phase_a_workers" "$((phase_a_end - phase_a_start))" "${peak_cpu:-?}" "${refusals:-0}"
  if [ "${refusals:-0}" -gt 0 ]; then
    summary+=("FAIL     gate fault: host load ($refusals capacity_exhausted refusals while $phase_a_workers scenarios ran side by side; rerun with fewer STACK_WORKERS)")
    failed=1
  fi
fi

dead="$(dead_containers)"
if [ -n "$dead" ]; then
  printf '\ncontainers down after the scenarios:\n%s\n' "$dead"
  summary+=("FAIL     containers down after the scenarios")
  failed=1
fi

printf '\n==== logcheck ====\n'
if bash "$here/logcheck.sh" "$logs_since"; then
  summary+=("PASS     logcheck")
else
  summary+=("FAIL     logcheck")
  failed=1
fi

if [ "${STACK_SWEEP:-1}" != 0 ]; then
  printf '\n==== sweep ====\n'
  sweep_started=$(date +%s)
  stack_compose exec -T -e STACK_SWEEP_WAIT="${STACK_SWEEP_WAIT:-240}" stack-runner bash /repo/scripts/stack/sweep.sh \
    "$run_since" "/repo/.stack/slot-$STACK_SLOT/sweep-scenarios.tsv" "/repo/.stack/slot-$STACK_SLOT/sweep-restarts.txt"
  rc=$?
  label="sweep ($(($(date +%s) - sweep_started))s)"
  case "$rc" in
    0) summary+=("PASS     $label") ;;
    2) summary+=("BLOCKED  $label"); blocked=1 ;;
    *) summary+=("FAIL     $label"); failed=1 ;;
  esac
  if [ "$qa_tenant" = 1 ]; then
    for worker in $(seq 1 "$workers"); do
      printf '\n==== sweep (QA tenant of worker %s) ====\n' "$worker"
      sweep_started=$(date +%s)
      touch "$STACK_STATE_DIR/sweep-scenarios-w$worker.tsv"
      stack_compose exec -T -e STACK_SWEEP_WAIT="${STACK_SWEEP_WAIT:-240}" -e STACK_WORKER="$worker" \
        -e STACK_BOOTSTRAPDECL="/repo/.stack/slot-$STACK_SLOT/bin/bootstrapdecl" stack-runner \
        bash /repo/scripts/stack/stack-qa-tenant.sh sweep "$run_since" "/repo/.stack/slot-$STACK_SLOT/sweep-scenarios-w$worker.tsv"
      rc=$?
      label="sweep QA tenant of worker $worker ($(($(date +%s) - sweep_started))s)"
      case "$rc" in
        0) summary+=("PASS     $label") ;;
        2) summary+=("BLOCKED  $label"); blocked=1 ;;
        *) summary+=("FAIL     $label"); failed=1 ;;
      esac
    done
  fi
fi

printf '\n==== stack slot %s summary ====\n' "$STACK_SLOT"
printf '%s\n' "${summary[@]}"
# The record's comment lines keep the run-wide failures next to the scenario
# numbers; a rerun repeats the log check and the sweep anyway.
printf '%s\n' "${summary[@]}" | grep -E '^(FAIL|FLAKY)' | sed 's/^/# /' >>"$STACK_STATE_DIR/failed-scenarios.txt"
if [ "${#failed_paths[@]}" -gt 0 ]; then
  printf '\nfailed scenarios: %s (STACK_SCENARIOS=failed, or make verify-stack-rerun on a kept slot)\n' \
    "$(grep -E '^[0-9]+$' "$STACK_STATE_DIR/failed-scenarios.txt" | paste -sd, -)"
fi
[ "$failed" -ne 0 ] && exit 1
[ "$blocked" -ne 0 ] && exit 2
exit 0
