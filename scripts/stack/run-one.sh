#!/usr/bin/env bash
# One scenario run of verify.sh or verify-target.sh, as schedule.py starts it
# on a worker:
#
#   run-one.sh <worker> <label> <scenario path>
#
# Runs the scenario as its declared tenant, records its time window in the
# run's sweep windows and in the worker's own, runs its log check over the
# lines naming its own ids (owners.py), and appends
#   <label> <path> <exit status> <logs 1|0> <start> <end> <worker>
# to $STACK_STATE_DIR/scenario-results.tsv.
#
# On the compose stack the scenario runs in stack-runner, and worker N runs
# "tenant: qa" scenarios as its own QA customer. On a deployed target
# (STACK_TARGET=staging) it runs here, and every worker shares the cluster's one
# QA customer and test tenant that verify-target.sh signed in and exported.
# The caller exports STACK_RUN_SINCE (epoch) and, on the stack,
# STACK_RUNNER_ENV_FILE.
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
worker=${1:?usage: run-one.sh <worker> <label> <scenario path>}
label=${2:?usage: run-one.sh <worker> <label> <scenario path>}
path=${3:?usage: run-one.sh <worker> <label> <scenario path>}

if [ "${STACK_TARGET:-stack}" = staging ]; then
  # shellcheck source=scripts/stack/test-tenant.sh
  . "$here/test-tenant.sh"
  run_it() { STACK_WORKER=1 run_scenario_as_its_tenant "$path"; }
  ledgers=("$STACK_STATE_DIR/sweep-ledger.jsonl" "$STACK_STATE_DIR/qa-tenant/sweep-ledger.jsonl"
    "$STACK_STATE_DIR/test-tenant/sweep-ledger.jsonl")
  owner_map() { python3 "$here/owners.py" map "${STACK_RUN_SINCE:-0}" "${ledgers[@]}"; }
else
  # shellcheck source=scripts/stack/common.sh
  . "$here/common.sh"
  # shellcheck source=scripts/stack/scenario-knobs.sh
  . "$here/scenario-knobs.sh"
  cd "$stack_repo_root" || exit 1
  # schedule.py reads the header from the checkout's path; the runner mounts it at /repo.
  case "$path" in "$stack_repo_root"/*) path="/repo/${path#"$stack_repo_root"/}" ;; esac
  run_it() {
    local scenario_file="$stack_repo_root/${path#/repo/}" knobs=() knob
    if grep -q '^# stack-runner: host$' "$scenario_file"; then
      # Docker ingress fixtures share host paths and compile with the host's Go cache.
      STACK_WORKER=$worker STACK_ENDPOINTS_FILE=/dev/null STACK_REPO="$stack_repo_root" bash "$scenario_file"
      return
    fi
    while IFS= read -r knob; do knobs+=(-e "$knob"); done < <(stack_scenario_knobs "$scenario_file" "$STACK_RUNNER_ENV_FILE")
    stack_compose exec -T ${knobs[@]+"${knobs[@]}"} -e STACK_WORKER="$worker" \
      -e STACK_DVR_WINDOW_SECONDS="${STACK_DVR_WINDOW_SECONDS:-120}" stack-runner \
      bash /repo/scripts/stack/stack-qa-tenant.sh run "$path"
  }
  # The demo tenant's and every QA worker's ledger, in the runner.
  owner_map() {
    stack_compose exec -T stack-runner sh -c 'python3 /repo/scripts/stack/owners.py map "$1" /tmp/fw-stack/sweep-ledger.jsonl /tmp/fw-stack/qa-tenant*/sweep-ledger.jsonl' \
      _ "${STACK_RUN_SINCE:-0}"
  }
fi

name="$(basename "$path" .sh)"
printf '\n==== %s ====\n' "$label"
[ "$worker" = 1 ] || echo "(worker $worker)"
scenario_since="$(date -u +%Y-%m-%dT%H:%M:%S.%NZ)"
window_start=$(date +%s)
run_it
scenario_rc=$?
window_end=$(date +%s)
printf '%s\t%s\t%s\n' "$name" "$window_start" "$window_end" | tee -a "$STACK_STATE_DIR/sweep-scenarios-w$worker.tsv" \
  >>"$STACK_STATE_DIR/sweep-scenarios.tsv"
# The scenario's log check counts only lines naming its own ids, or none
# (owners.py, logcheck.sh).
owners="$STACK_STATE_DIR/owners-w$worker.tsv"
owner_map >"$owners" 2>/dev/null || : >"$owners"
logs_ok=1
STACK_LOGCHECK_OWNERS="$owners" bash "$here/logcheck.sh" "$scenario_since" "$name" || logs_ok=0
printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$label" "$path" "$scenario_rc" "$logs_ok" "$window_start" "$window_end" "$worker" \
  >>"$STACK_STATE_DIR/scenario-results.tsv"
