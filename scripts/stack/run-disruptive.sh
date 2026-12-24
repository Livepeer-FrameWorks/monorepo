#!/usr/bin/env bash
# Runs a staging run's disruptive scenarios (verify-target.sh), one at a time:
#
#   run-disruptive.sh <jobs file>     "<label>\t<path>" lines, in order
#   run-disruptive.sh gate            only the health gate, once
#   run-disruptive.sh restore <dir>   lift the faults a killed run recorded in
#                                     <dir> (its STACK_STATE_DIR/faults)
#
# The target must be the staging cluster (staging_guard.py). Before the first
# scenario and after each one the health gate must pass: every service and edge
# unit or container is running, no fault rules or dead-man timers are on any
# host, no database disk is close to refusing writes, the public endpoints
# answer, services and edges run their release, and the edge release targets
# are as they were at the start.
#
# Whatever a scenario leaves broken is restored here, also when this runner is
# interrupted. When something stays broken the run stops: the reason and the
# repair commands go to STACK_STATE_DIR/disruptive-stopped.
#
# Exit status: 0 every scenario ran (their results are in
# scenario-results.tsv); 2 refused, or the target was unhealthy before the
# first; 3 stopped because something stayed broken; 130/143 interrupted.
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC2034 # staging-faults.sh finds the guard through it
STACK_LIB_DIR=$here
: "${STACK_STATE_DIR:=/tmp/fw-stack}"
: "${STACK_GATE_SECONDS:=420}"
# shellcheck source=scripts/stack/staging-faults.sh
. "$here/staging-faults.sh"
# shellcheck source=scripts/stack/staging-disk.sh
. "$here/staging-disk.sh"
stopped_file="$STACK_STATE_DIR/disruptive-stopped"
targets_before="$STACK_STATE_DIR/release-targets-before.json"
# What a scenario that changed the release targets found (edge_release_staging.sh);
# it exists until they are back, also after a killed run.
export STACK_RELEASE_JOURNAL="${STACK_RELEASE_JOURNAL:-$here/../../.stack/staging-edge-release-open.json}"

operator_cli() { "$STACK_VERIFY_CLI" --context "$STACK_CLI_CONTEXT" "$@"; }
release_targets() { operator_cli cluster releases target list --manifest "$STACK_CLI_MANIFEST" --output json; }

# host_findings <host> <unit>...: what is broken on one host, with its repair.
# The service map names a unit for every service, but a service deployed as a
# container has none: its container carries the unit's name. nginx runs under
# its package's unit.
host_findings() {
  local host=$1 script out unit kind what
  shift
  # shellcheck disable=SC2016 # the host's shell expands it
  script='for u in "$@"; do
  [ "$u" = frameworks-nginx.service ] && u=nginx.service
  if [ "$(systemctl show --property=LoadState --value "$u")" = not-found ]; then
    c=${u%.service}
    case "$(docker inspect --type container --format "{{.State.Status}} {{with .State.Health}}{{.Status}}{{end}}" "$c" 2>/dev/null)" in
      "") echo "missing $c" ;;
      "running unhealthy") echo "unhealthy $c" ;;
      running*) ;;
      paused*) echo "cpaused $c" ;;
      *) echo "cdown $c" ;;
    esac
    continue
  fi
  systemctl is-active --quiet "$u" || { echo "down $u"; continue; }
  ps -o stat= -p "$(systemctl show --property=MainPID --value "$u")" | grep -q "^T" && echo "paused $u"
done
for t in iptables ip6tables; do
  if "$t" -w -S 2>/dev/null | grep -Eq "FW_FAULT_|FW_SMOKE_SMTP"; then echo "rules $t"; fi
done
systemctl list-units --all --plain --no-legend "fw-stack-deadman-*.timer" | while read -r u _; do echo "timer $u"; done
'"$STAGING_DISK_SCRIPT"'
echo checked'
  out=$(staging_root "$host" "$script" "$@" 2>/dev/null)
  case "$out" in
    *checked) ;;
    *) printf '%s cannot be read over SSH\n' "$host"; return ;;
  esac
  while read -r kind what; do
    unit=${what%.service}
    case "$kind" in
      down) printf '%s: %s is not running. Repair: %s\n' "$host" "$unit" "$(staging_root_command "$host" "systemctl start $what")" ;;
      paused) printf '%s: %s is paused. Repair: %s\n' "$host" "$unit" "$(staging_root_command "$host" "systemctl kill --signal=SIGCONT $what")" ;;
      missing) printf '%s: %s has neither a systemd unit nor a container. Repair: deploy it again with the operator CLI\n' "$host" "$unit" ;;
      unhealthy) printf '%s: container %s is unhealthy. Repair: %s\n' "$host" "$unit" "$(staging_root_command "$host" "docker restart $what")" ;;
      cpaused) printf '%s: container %s is paused. Repair: %s\n' "$host" "$unit" "$(staging_root_command "$host" "docker unpause $what")" ;;
      cdown) printf '%s: container %s is not running. Repair: %s\n' "$host" "$unit" "$(staging_root_command "$host" "docker start $what")" ;;
      disk) # shellcheck disable=SC2086 # two numbers
        staging_disk_finding "$host" $what ;;
      rules) printf '%s: fault rules are left in %s. Repair: %s\n' "$host" "$what" "$(staging_root_command "$host" "$(staging_net_restore)")" ;;
      timer) printf '%s: %s is still armed, so a fault may still be open. Repair: %s\n' "$host" "$what" "$(staging_root_command "$host" "systemctl start ${what%.timer}.service; systemctl stop $what")" ;;
    esac
  done <<<"$out"
}

# gate_findings: everything that is not as it should be, one line each.
gate_findings() {
  local host units url file work before
  while IFS= read -r host; do
    units=$(awk -F '|' -v h="$host" '$2 == h && !seen[$3]++ { print $3 }' "$STAGING_SERVICE_MAP_FILE")
    # shellcheck disable=SC2086 # unit names have no spaces
    host_findings "$host" $units
  done < <(awk -F '|' 'NF == 3 && $1 !~ /^#/ && !seen[$2]++ { print $2 }' "$STAGING_SERVICE_MAP_FILE")
  for file in "$(staging_fault_dir)"/*@*; do
    [ -f "$file" ] && printf '%s: %s. Repair: %s\n' "$(staging_fault_field "$file" 1)" "$(staging_fault_field "$file" 3)" \
      "$(staging_root_command "$(staging_fault_field "$file" 1)" "$(staging_fault_field "$file" 4)")"
  done
  for url in "$BRIDGE_URL/health" "$FOGHORN_A_URL/ready" "$FOGHORN_B_URL/ready"; do
    curl -fs -m 10 -o /dev/null "$url" || printf '%s does not answer\n' "$url"
  done
  work="$STACK_STATE_DIR/gate"
  mkdir -p "$work"
  operator_cli cluster status --evidence --manifest "$STACK_CLI_MANIFEST" >"$work/services-gate.json" 2>"$work/services-gate.log" ||
    printf 'cluster status failed: %s\n' "$work/services-gate.log"
  operator_cli cluster edges rollout status --evidence --manifest "$STACK_CLI_MANIFEST" >"$work/edges-gate.json" 2>"$work/edges-gate.log" ||
    printf 'cluster edges rollout status failed: %s\n' "$work/edges-gate.log"
  python3 "$here/deployment_evidence.py" settled --point gate "$work" | sed 's/^ *//'
  if release_targets >"$work/targets.json" 2>"$work/targets.log"; then
    before=$targets_before
    [ -s "$STACK_RELEASE_JOURNAL" ] && before=$STACK_RELEASE_JOURNAL
    if [ -s "$before" ]; then
      python3 "$here/release_targets.py" changes "$before" "$work/targets.json"
    fi
  else
    printf 'the edge release targets cannot be read: %s\n' "$work/targets.log"
  fi
}

# health_gate: waits up to STACK_GATE_SECONDS for no findings; prints the last ones.
health_gate() {
  local deadline findings
  deadline=$(($(date +%s) + STACK_GATE_SECONDS))
  while :; do
    findings=$(gate_findings)
    [ -z "$findings" ] && return 0
    [ "$(date +%s)" -lt "$deadline" ] || break
    sleep "${STACK_GATE_DELAY:-15}"
  done
  printf '%s\n' "$findings"
  return 1
}

child=''
interrupted() { # interrupted <exit status>
  trap '' INT TERM HUP
  echo 'interrupted: restoring before leaving' >&2
  if [ -n "$child" ]; then
    # The scenario's own exit trap restores first; give it time to.
    kill -TERM -- "-$child" 2>/dev/null
    wait "$child" 2>/dev/null
    # An edge going back to its release takes longer than any other restore.
    limit=${STACK_INTERRUPT_SECONDS:-120}
    [ ! -s "$STACK_RELEASE_JOURNAL" ] || { limit=${STACK_RELEASE_BACK_SECONDS:-1500}; echo "waiting up to $limit s for the edge to return to its release" >&2; }
    for _ in $(seq "$limit"); do
      kill -0 -- "-$child" 2>/dev/null || break
      sleep 1
    done
  fi
  if [ -s "$STACK_RELEASE_JOURNAL" ] && release_targets >"$targets_before.now" 2>/dev/null; then
    python3 "$here/release_targets.py" changes "$STACK_RELEASE_JOURNAL" "$targets_before.now" | sed 's/^/STILL BROKEN: /' >&2
  fi
  staging_faults_restore_all || echo "STILL BROKEN: rerun $0 restore $(staging_fault_dir)" >&2
  exit "$1"
}

case "${1:?usage: run-disruptive.sh <jobs file> | gate | restore <dir>}" in
  gate)
    staging_disruption_allowed || exit 2
    health_gate && echo 'health gate: ok'
    exit
    ;;
  restore)
    export STACK_FAULT_DIR=${2:?usage: run-disruptive.sh restore <dir>}
    staging_faults_restore_all
    exit
    ;;
esac

jobs_file=$1
rm -f "$stopped_file"
staging_disruption_allowed || exit 2
export STACK_FAULT_DIR="${STACK_FAULT_DIR:-$STACK_STATE_DIR/faults}"
trap 'interrupted 130' INT
trap 'interrupted 143' TERM HUP
release_targets >"$targets_before" 2>/dev/null || rm -f "$targets_before"
if ! findings=$(health_gate); then
  { echo 'the target was unhealthy before the first disruptive scenario:'; printf '%s\n' "$findings"; } | tee "$stopped_file" >&2
  exit 2
fi
# The targets are as the earlier run found them and the edges run them.
rm -f "$STACK_RELEASE_JOURNAL"
while IFS=$'\t' read -r label path <&3; do
  [ -n "$path" ] || continue
  # In its own process group, so that an interrupt reaches the scenario and
  # what it started, and this shell acts on it at once.
  set -m
  bash "${STACK_RUN_ONE:-$here/run-one.sh}" 1 "$label" "$path" 3<&- </dev/null &
  child=$!
  set +m
  wait "$child"
  # What the scenario left running: publishers, SSH forwards.
  kill -TERM -- "-$child" 2>/dev/null
  child=''
  staging_faults_restore_all
  if ! findings=$(health_gate); then
    {
      echo "$label left the target broken, so the run stopped there:"
      printf '%s\n' "$findings"
    } | tee "$stopped_file" >&2
    exit 3
  fi
  echo "health gate after $label: ok"
done 3<"$jobs_file"
exit 0
