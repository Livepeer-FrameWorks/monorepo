#!/usr/bin/env bash
# One scenario run of verify.sh, as schedule.py starts it on a worker:
#
#   run-one.sh <worker> <label> <runner path>
#
# Runs the scenario in stack-runner as its declared tenant (worker N's QA
# customer for "tenant: qa"), records its time window in the run's sweep
# windows and in the worker's own, runs its log check over the lines naming
# its own ids (owners.py), and appends
#   <label> <path> <exit status> <logs 1|0> <start> <end> <worker>
# to $STACK_STATE_DIR/scenario-results.tsv.
#
# verify.sh exports STACK_RUN_SINCE and STACK_RUNNER_ENV_FILE.
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/stack/common.sh
. "$here/common.sh"
# shellcheck source=scripts/stack/scenario-knobs.sh
. "$here/scenario-knobs.sh"
cd "$stack_repo_root" || exit 1

worker=${1:?usage: run-one.sh <worker> <label> <runner path>}
label=${2:?usage: run-one.sh <worker> <label> <runner path>}
path=${3:?usage: run-one.sh <worker> <label> <runner path>}
# schedule.py reads the header from the checkout's path; the runner mounts it at /repo.
case "$path" in "$stack_repo_root"/*) path="/repo/${path#"$stack_repo_root"/}" ;; esac
name="$(basename "$path" .sh)"
printf '\n==== %s ====\n' "$label"
[ "$worker" = 1 ] || echo "(worker $worker)"
scenario_since="$(date -u +%Y-%m-%dT%H:%M:%S.%NZ)"
window_start=$(date +%s)
scenario_file="$stack_repo_root/${path#/repo/}"
if grep -q '^# stack-runner: host$' "$scenario_file"; then
  # Docker ingress fixtures share host paths and compile with the host's Go cache.
  STACK_WORKER=$worker STACK_ENDPOINTS_FILE=/dev/null STACK_REPO="$stack_repo_root" bash "$scenario_file"
else
  knobs=()
  while IFS= read -r knob; do knobs+=(-e "$knob"); done < <(stack_scenario_knobs "$scenario_file" "$STACK_RUNNER_ENV_FILE")
  stack_compose exec -T ${knobs[@]+"${knobs[@]}"} -e STACK_WORKER="$worker" \
    -e STACK_DVR_WINDOW_SECONDS="${STACK_DVR_WINDOW_SECONDS:-120}" stack-runner \
    bash /repo/scripts/stack/stack-qa-tenant.sh run "$path"
fi
scenario_rc=$?
window_end=$(date +%s)
printf '%s\t%s\t%s\n' "$name" "$window_start" "$window_end" | tee -a "$STACK_STATE_DIR/sweep-scenarios-w$worker.tsv" \
  >>"$STACK_STATE_DIR/sweep-scenarios.tsv"
# Ids each scenario created this run, from the demo and every QA worker's
# ledger: the scenario's log check counts only lines naming its own ids, or
# none (owners.py, logcheck.sh).
owners="$STACK_STATE_DIR/owners-w$worker.tsv"
stack_compose exec -T stack-runner sh -c 'python3 /repo/scripts/stack/owners.py map "$1" /tmp/fw-stack/sweep-ledger.jsonl /tmp/fw-stack/qa-tenant*/sweep-ledger.jsonl' \
  _ "${STACK_RUN_SINCE:-0}" >"$owners" 2>/dev/null || : >"$owners"
logs_ok=1
STACK_LOGCHECK_OWNERS="$owners" bash "$here/logcheck.sh" "$scenario_since" "$name" || logs_ok=0
printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$label" "$path" "$scenario_rc" "$logs_ok" "$window_start" "$window_end" "$worker" \
  >>"$STACK_STATE_DIR/scenario-results.tsv"
