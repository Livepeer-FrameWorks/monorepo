#!/usr/bin/env bash
# One command for "is the monorepo still working end to end": brings up a
# production-shaped stack slot, runs the scenarios inside it, checks every
# container's logs for defect signatures, and tears the slot down.
#
#   STACK_SLOT=N            slot (default 1)
#   STACK_SCENARIOS=...     default | manual | all | failed | 01,04,... (scenarios/list.sh);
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
  exec bash "$here/verify-target.sh"
fi
# shellcheck source=scripts/stack/common.sh
. "$here/common.sh"
# shellcheck source=scripts/stack/scenario-knobs.sh
. "$here/scenario-knobs.sh"
cd "$stack_repo_root" || exit 1
# Another checkout's stack in this slot is neither reused nor torn down.
stack_require_slot || exit 1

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
done < <(stack_compose exec -T -e STACK_SCENARIOS="${STACK_SCENARIOS:-default}" \
  -e STACK_FAILED_FILE="/repo/.stack/slot-$STACK_SLOT/failed-scenarios.txt" stack-runner \
  bash /repo/scripts/stack/scenarios/list.sh)
[ "${#scenarios[@]}" -gt 0 ] || { echo "no scenarios selected (STACK_SCENARIOS=${STACK_SCENARIOS:-default})"; exit 1; }
cli_scenarios=0
for path in "${scenarios[@]}"; do
  grep -q 'bin/cli\|cli-context\.sh' "$stack_repo_root/${path#/repo/}" && cli_scenarios=1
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
  stack_compose exec -T -e STACK_BOOTSTRAPDECL="/repo/.stack/slot-$STACK_SLOT/bin/bootstrapdecl" stack-runner \
    bash /repo/scripts/stack/stack-qa-tenant.sh login ||
    echo 'WARN: QA tenant sign-in failed; QA tenant scenarios will report BLOCKED' >&2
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
# run_scenario <runner path> <label>: one run of the scenario and its log
# check, recorded in the sweep windows. Sets scenario_rc and logs_ok.
run_scenario() {
  local path=$1 label=$2 name scenario_since window_start scenario_file knobs knob
  name="$(basename "$path" .sh)"
  printf '\n==== %s ====\n' "$label"
  scenario_since="$(date -u +%Y-%m-%dT%H:%M:%S.%NZ)"
  window_start=$(date +%s)
  scenario_file="$stack_repo_root/${path#/repo/}"
  if grep -q '^# stack-runner: host$' "$scenario_file"; then
    # Docker ingress fixtures share host paths and compile with the host's Go cache.
    STACK_ENDPOINTS_FILE=/dev/null STACK_REPO="$stack_repo_root" bash "$scenario_file"
  else
    knobs=()
    while IFS= read -r knob; do knobs+=(-e "$knob"); done < <(stack_scenario_knobs "$scenario_file" "$runner_env")
    stack_compose exec -T ${knobs[@]+"${knobs[@]}"} -e STACK_DVR_WINDOW_SECONDS="${STACK_DVR_WINDOW_SECONDS:-120}" stack-runner \
      bash /repo/scripts/stack/stack-qa-tenant.sh run "$path"
  fi
  scenario_rc=$?
  printf '%s\t%s\t%s\n' "$name" "$window_start" "$(date +%s)" >>"$sweep_windows"
  logs_ok=1
  # Ids each scenario created this run (owners.py), from the demo and QA
  # tenants' ledgers: the scenario's log check counts only its own lines.
  stack_compose exec -T stack-runner sh -c 'python3 /repo/scripts/stack/owners.py map "$1" /tmp/fw-stack/sweep-ledger.jsonl /tmp/fw-stack/qa-tenant/sweep-ledger.jsonl /tmp/fw-stack/qa-tenant-*/sweep-ledger.jsonl 2>/dev/null' _ "$run_since" \
    >"$STACK_STATE_DIR/owners.tsv" 2>/dev/null || : >"$STACK_STATE_DIR/owners.tsv"
  STACK_LOGCHECK_OWNERS="$STACK_STATE_DIR/owners.tsv" bash "$here/logcheck.sh" "$scenario_since" "$name" || logs_ok=0
}
# A scenario that failed is recorded for STACK_SCENARIOS=failed and, unless
# STACK_RERUN_FAILED=0, runs once more after the others. Passing then marks it
# FLAKY, never PASS: the run still fails, and the failure stays in the record.
failed_paths=()
for path in "${scenarios[@]}"; do
  name="$(basename "$path" .sh)"
  for iteration in $(seq 1 "$repeat"); do
    label="$name ($iteration/$repeat)"
    run_scenario "$path" "$label"
    case "$scenario_rc" in
      0) summary+=("PASS     $label") ;;
      2) summary+=("BLOCKED  $label"); blocked=1 ;;
      *) summary+=("FAIL     $label (exit $scenario_rc)"); failed=1 ;;
    esac
    if [ "$logs_ok" = 1 ]; then
      summary+=("PASS     $label logs")
    else
      summary+=("FAIL     $label logs")
      failed=1
    fi
    if [ "$logs_ok" = 0 ] || { [ "$scenario_rc" != 0 ] && [ "$scenario_rc" != 2 ]; }; then
      case " ${failed_paths[*]-} " in *" $path "*) ;; *) failed_paths+=("$path") ;; esac
    fi
  done
done
if [ "${STACK_RERUN_FAILED:-1}" != 0 ]; then
  for path in ${failed_paths[@]+"${failed_paths[@]}"}; do
    label="$(basename "$path" .sh) (rerun after a failure)"
    run_scenario "$path" "$label"
    if [ "$scenario_rc" = 0 ] && [ "$logs_ok" = 1 ]; then
      summary+=("FLAKY    $label: failed, then passed; the run still fails")
    else
      summary+=("FAIL     $label: failed again (exit $scenario_rc, logs $([ "$logs_ok" = 1 ] && echo ok || echo failed))")
    fi
  done
fi
for path in ${failed_paths[@]+"${failed_paths[@]}"}; do
  name="$(basename "$path")"
  echo "${name%%-*}"
done >"$STACK_STATE_DIR/failed-scenarios.txt"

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
    printf '\n==== sweep (QA tenant) ====\n'
    sweep_started=$(date +%s)
    stack_compose exec -T -e STACK_SWEEP_WAIT="${STACK_SWEEP_WAIT:-240}" \
      -e STACK_BOOTSTRAPDECL="/repo/.stack/slot-$STACK_SLOT/bin/bootstrapdecl" stack-runner \
      bash /repo/scripts/stack/stack-qa-tenant.sh sweep "$run_since" "/repo/.stack/slot-$STACK_SLOT/sweep-scenarios.tsv"
    rc=$?
    label="sweep QA tenant ($(($(date +%s) - sweep_started))s)"
    case "$rc" in
      0) summary+=("PASS     $label") ;;
      2) summary+=("BLOCKED  $label"); blocked=1 ;;
      *) summary+=("FAIL     $label"); failed=1 ;;
    esac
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
