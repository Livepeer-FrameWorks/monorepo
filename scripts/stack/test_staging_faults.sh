#!/usr/bin/env bash
# Unit checks for the faults disruptive staging scenarios cause and their
# restore (staging-faults.sh, staging-adapter.sh, run-disruptive.sh), against
# simulated hosts: a stub ssh runs the real remote command line with stub sudo,
# systemctl, systemd-run, iptables and wg that keep each host's state in files.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(cd "$(mktemp -d "${TMPDIR:-/tmp}/fw-stack-faults-test.XXXXXX")" && pwd)
trap 'rm -rf "$work"' EXIT
failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}

mkdir -p "$work/runner" "$work/host-bin" "$work/hosts"
cat >"$work/runner/ssh" <<'EOF2'
#!/usr/bin/env bash
# Stub: runs the remote command line on a simulated host, as sshd's login shell would.
forward=''
while [ $# -gt 0 ]; do
  case "$1" in -n | -N) shift ;; -o) shift 2 ;; -L) forward=$2; shift 2 ;; *) break ;; esac
done
export HOST_DIR="$HOSTS/${1#*@}"
shift
if [ -n "$forward" ]; then
  echo "$forward" >>"$HOST_DIR/forwards"
  echo $$ >>"$HOSTS/forward-pids"
  exec sleep 300
fi
printf '%s\n' "$*" >>"$HOST_DIR/calls"
[ -e "$HOST_DIR/unreachable" ] && exit 255
SSH_CONNECTION='198.51.100.7 50000 10.0.0.1 2222' PATH="$HOST_BIN:$PATH" exec sh -c "$*" </dev/null
EOF2
cat >"$work/runner/curl" <<'EOF2'
#!/bin/sh
[ ! -e "$HOSTS/endpoints-down" ]
EOF2
cat >"$work/runner/cli" <<'EOF2'
#!/usr/bin/env bash
case "$*" in
  *'target list'*) cat "$HOSTS/targets.json" ;;
  *'cluster status --evidence'*) echo '{"release_version":"v1","services":[{"name":"bridge","replicas":[{"deployed":"v1"}]}]}' ;;
  *'rollout status --evidence'*) cat "$HOSTS/edges.json" ;;
  *) exit 2 ;;
esac
EOF2
cat >"$work/host-bin/sudo" <<'EOF2'
#!/bin/sh
[ "$1" = -n ] && shift
exec "$@"
EOF2
cat >"$work/host-bin/systemctl" <<'EOF2'
#!/usr/bin/env bash
# Units are files u-<unit> holding running|paused|down; timers are timer-<unit>.
action=$1
shift
signal='' who=all
units=()
for a in "$@"; do
  case "$a" in --signal=*) signal=${a#*=} ;; --kill-who=*) who=${a#*=} ;; --*) ;; *) units+=("$a") ;; esac
done
u=${units[0]:-}
case "$action" in
  is-active) case "$u" in *.timer) [ -e "$HOST_DIR/timer-${u%.timer}" ] ;; *) grep -Eq 'running|paused' "$HOST_DIR/u-$u" 2>/dev/null ;; esac ;;
  start)
    [ -e "$HOST_DIR/cannot-start" ] && exit 1
    grep -q paused "$HOST_DIR/u-$u" || echo running >"$HOST_DIR/u-$u" ;;
  restart) echo running >"$HOST_DIR/u-$u" ;;
  stop) case "$u" in *.timer) rm -f "$HOST_DIR/timer-${u%.timer}" ;; *) echo down >"$HOST_DIR/u-$u" ;; esac ;;
  kill)
    # A signal to the whole unit reaches its processes and still fails when one
    # of the others cannot take it; the unit then restarts itself.
    if [ "$signal" = SIGKILL ] && [ "$who" != main ]; then
      echo running >"$HOST_DIR/u-$u"
      echo "Failed to kill unit $u: Failed to send signal SIGKILL to auxiliary processes: Invalid argument" >&2
      exit 1
    fi
    case "$signal" in
      SIGSTOP) echo paused >"$HOST_DIR/u-$u" ;;
      SIGCONT) if grep -q paused "$HOST_DIR/u-$u"; then echo running >"$HOST_DIR/u-$u"; fi ;;
      SIGKILL) echo restarting >"$HOST_DIR/u-$u" ;;
    esac ;;
  show)
    case "$*" in
      *LoadState*) if [ -e "$HOST_DIR/u-$u" ]; then echo loaded; else echo not-found; fi ;;
      *) echo "$u" ;;
    esac ;;
  reset-failed) ;;
  list-units) for t in "$HOST_DIR"/timer-*; do [ -e "$t" ] && echo "${t##*/timer-}.timer loaded active waiting x"; done ;;
  *) exit 2 ;;
esac
EOF2
cat >"$work/host-bin/docker" <<'EOF2'
#!/usr/bin/env bash
# Stub: containers are files c-<name> holding "<status> <health>".
[ "$1" = inspect ] || exit 2
cat "$HOST_DIR/c-${!#}" 2>/dev/null
EOF2
cat >"$work/host-bin/ps" <<'EOF2'
#!/usr/bin/env bash
if grep -q paused "$HOST_DIR/u-${!#}"; then echo Tsl; else echo Ssl; fi
EOF2
cat >"$work/host-bin/systemd-run" <<'EOF2'
#!/usr/bin/env bash
[ -e "$HOST_DIR/no-timers" ] && exit 1
for a in "$@"; do case "$a" in --unit=*) unit=${a#*=} ;; --on-active=*) after=${a#*=} ;; esac; done
printf '%s\n' "${!#}" >"$HOST_DIR/timer-$unit"
echo "$after" >"$HOST_DIR/on-active"
EOF2
cat >"$work/host-bin/iptables" <<'EOF2'
#!/usr/bin/env python3
"""Stub: chains and rules per host and family, with iptables' own refusals."""
import json, os, sys
family = os.path.basename(sys.argv[0])
path = os.path.join(os.environ["HOST_DIR"], family + ".json")
try:
    chains = json.load(open(path))
except OSError:
    chains = {"INPUT": [], "OUTPUT": []}
args = [a for a in sys.argv[1:] if a != "-w"]
op, rest = args[0], args[1:]
if op == "-S":
    names = rest or list(chains)
    if any(n not in chains for n in names):
        sys.exit(1)
    for n in names:
        print("-N " + n)
        for rule in chains[n]:
            print(f"-A {n} {rule}")
    sys.exit(0)
name, rule = rest[0], " ".join(rest[1:])
if op == "-N":
    if name in chains: sys.exit(1)
    chains[name] = []
elif name not in chains:
    sys.exit(1)
elif op in ("-A", "-I"):
    target = rest[-1]
    if rest[-2] != "-j" or (target.startswith("FW_") and target not in chains): sys.exit(1)
    chains[name].insert(0 if op == "-I" else len(chains[name]), rule)
elif op == "-D":
    if rule not in chains[name]: sys.exit(1)
    chains[name].remove(rule)
elif op == "-C":
    sys.exit(0 if rule in chains[name] else 1)
elif op == "-F":
    chains[name] = []
elif op == "-X":
    if chains[name] or any(f"-j {name}" in r for rules in chains.values() for r in rules): sys.exit(1)
    del chains[name]
else:
    sys.exit(2)
json.dump(chains, open(path, "w"))
EOF2
cp "$work/host-bin/iptables" "$work/host-bin/ip6tables"
printf '#!/bin/sh\nprintf "wg0\\t51820\\n"\n' >"$work/host-bin/wg"
cat >"$work/host-bin/sed" <<'EOF2'
#!/bin/sh
# Stub: the host's /etc/frameworks is in its state directory.
[ $# -gt 2 ] || exec /usr/bin/sed "$@"
[ -e "$HOST_DIR/${3##*/}" ] || exit 1
script=$2 file=$3
exec /usr/bin/sed "$1" "$script" "$HOST_DIR/${file##*/}"
EOF2
cat >"$work/host-bin/df" <<'EOF2'
#!/bin/sh
# Stub: the database's disk, "<size> <free>" in MiB in the host's file disk.
read -r size free <"$HOST_DIR/disk" || exit 1
printf 'Filesystem 1048576-blocks Used Available Capacity Mounted on\n/dev/sdb %s 0 %s 0%% /srv\n' "$size" "$free"
EOF2
cat >"$work/host-bin/getent" <<'EOF2'
#!/bin/sh
grep "^$1 $2 " "$HOST_DIR/names" | cut -d ' ' -f 3- | awk '{ print $1 "  STREAM " $1 }'
EOF2
printf '#!/bin/sh\ncat "$HOST_DIR/addresses"\n' >"$work/host-bin/ip"
chmod +x "$work"/runner/* "$work"/host-bin/*

manifest="$work/gitops/clusters/staging/cluster.yaml"
mkdir -p "$(dirname "$manifest")" "$work/target"
printf '%s\n' 'registry_owner: frameworks-gitops-staging' 'profile: staging' 'root_domain: staging.frameworks.network' >"$manifest"
map="$work/target/service-map.txt"
printf '%s\n' 'foghorn-eu|ops@eu1|frameworks-foghorn.service' 'foghorn-eu|ops@eu2|frameworks-foghorn.service' \
  'commodore|ops@core|frameworks-commodore.service' 'edge|ops@edge|frameworks-helmsman.service' \
  'edge|ops@edge|frameworks-mistserver.service' 'edge|ops@edge|frameworks-caddy.service' \
  'chartroom|ops@eu1|frameworks-chartroom.service' 'metabase|ops@core|frameworks-metabase.service' \
  'nginx|ops@eu1|frameworks-nginx.service' >"$map"
export STACK_HOSTS_FILE="$work/target/hosts.txt"
printf '%s\n' 'fw-stg-eu-1|ops@eu1' 'fw-stg-eu-2|ops@eu2' 'fw-stg-core|ops@core' >"$STACK_HOSTS_FILE"
printf "STACK_CLI_MANIFEST='%s'\nSTAGING_SERVICE_MAP_FILE='%s'\n" "$manifest" "$map" >"$work/target/target.env"
echo '{"gitops":{"cluster":"staging"}}' >"$work/target/context.json"
export HOSTS="$work/hosts" HOST_BIN="$work/host-bin" PATH="$work/runner:$PATH"
export STACK_CLI_MANIFEST="$manifest" STAGING_SERVICE_MAP_FILE="$map" STACK_CLI_CONTEXT_FILE="$work/target/context.json"
export BRIDGE_URL=https://bridge.staging.frameworks.network FOGHORN_A_URL=https://foghorn.eu.staging.frameworks.network \
  FOGHORN_B_URL=https://foghorn.us.staging.frameworks.network EDGE_A_HOST=edge-eu.staging.frameworks.network EDGE_B_HOST=edge-us.staging.frameworks.network
export STACK_STATE_DIR="$work/state" STACK_RESTORE_TRIES=2 STACK_RESTORE_DELAY=0 STACK_GATE_SECONDS=0 STACK_GATE_DELAY=0
export STACK_VERIFY_CLI="$work/runner/cli" STACK_CLI_CONTEXT=staging STACK_LIB_DIR="$here" STACK_SMTP_PORT=587
unset STACK_FAULT_DIR STACK_RUN_STATE_DIR

reset() {
  rm -rf "$work/state" "$work/hosts"
  mkdir -p "$work/state" "$work"/hosts/{eu1,eu2,core,edge}
  local host
  for host in eu1 eu2; do echo running >"$work/hosts/$host/u-frameworks-foghorn.service"; done
  echo running >"$work/hosts/core/u-frameworks-commodore.service"
  for host in helmsman mistserver caddy; do echo running >"$work/hosts/edge/u-frameworks-$host.service"; done
  # Containers have no systemd unit, and nginx keeps its package's unit name.
  echo 'running healthy' >"$work/hosts/eu1/c-frameworks-chartroom"
  echo 'running ' >"$work/hosts/core/c-frameworks-metabase"
  echo running >"$work/hosts/eu1/u-nginx.service"
  # A database node and its disk: 32 GB with plenty free.
  echo '--fs_data_dirs=/var/lib/yugabyte/data' >"$work/hosts/eu1/tserver.conf"
  echo '31950 9000' >"$work/hosts/eu1/disk"
  echo '{"targets":[{"cluster_id":"eu","channel":"rc","pinned_version":"v1","follows_channel":false,"paused":false,"rollout_plan":{}}]}' >"$work/hosts/targets.json"
  echo '{"converged":true}' >"$work/hosts/edges.json"
}
adapter() ( # adapter <command...>: with the staging adapter loaded, as a scenario has it
  blocked() { echo "BLOCKED $*" >&2; }
  # shellcheck source=scripts/stack/staging-adapter.sh
  . "$here/staging-adapter.sh"
  "$@"
)
unit() { [ "$(cat "$work/hosts/$1/u-frameworks-$2.service")" = "$3" ]; }
timers() { find "$work/hosts" -name 'timer-fw-*' | wc -l | tr -d ' '; }
records() { find "$work/state" -path '*faults/*' -type f 2>/dev/null | wc -l | tr -d ' '; }
rules() { cat "$work/hosts/$1"/ip*tables.json 2>/dev/null; }
nothing_left() { [ "$(timers)" = 0 ] && [ "$(records)" = 0 ] && ! rules '*' | grep -q FW_ && ! grep -REq 'down|paused' "$work"/hosts/*/u-*; }
fire_deadman() { # fire_deadman <host>: what the host does when the timer elapses
  local timer
  for timer in "$work/hosts/$1"/timer-fw-*; do
    HOST_DIR="$work/hosts/$1" PATH="$work/host-bin:$PATH" sh -c "$(cat "$timer")"
    rm -f "$timer"
  done
}

stop_start() {
  reset
  adapter stack_ctl stop foghorn-eu commodore || return 1
  unit eu1 foghorn down && unit eu2 foghorn down && unit core commodore down && [ "$(timers)" = 3 ] && [ "$(records)" = 3 ] || return 1
  [ "$(cat "$work/hosts/eu1/on-active")" = 900s ] || return 1
  adapter stack_ctl start foghorn-eu commodore && nothing_left
}
expect "a stop reaches every replica of every named service, arms a dead-man each, and start clears it all" stop_start
one_replica() {
  reset
  [ "$(adapter service_replicas foghorn-eu commodore | tr '\n' ' ')" = 'foghorn-eu@1 foghorn-eu@2 commodore@1 ' ] || return 1
  adapter stack_ctl kill foghorn-eu@2 && unit eu1 foghorn running && unit eu2 foghorn down || return 1
  adapter stack_running foghorn-eu@1 && ! adapter stack_running foghorn-eu && adapter stack_ctl start foghorn-eu@2 && nothing_left
}
expect "one replica can be killed and started by its number" one_replica
kills_are_recorded() {
  reset
  rm -f "$work/state/harness-kills.tsv"
  adapter stack_ctl stop foghorn-eu@1 && adapter stack_ctl start foghorn-eu@1 && [ ! -e "$work/state/harness-kills.tsv" ] || return 1
  adapter stack_ctl kill foghorn-eu@2 && adapter stack_ctl start foghorn-eu@2 &&
    [ "$(cut -f2- "$work/state/harness-kills.tsv")" = $'fw-stg-eu-2\tframeworks-foghorn.service' ]
}
expect "a kill is recorded for the sweep's crash check under the doctor's host name, a stop is not" kills_are_recorded
helmsman_only() {
  reset
  adapter helmsman_ctl stop edge && unit edge helmsman down && unit edge mistserver running && unit edge caddy running &&
    adapter helmsman_ctl start edge && adapter helmsman_ctl restart edge && nothing_left
}
expect "helmsman_ctl touches only the edge's Helmsman" helmsman_only
pause_unpause() {
  reset
  adapter stack_ctl pause commodore && unit core commodore paused && adapter stack_ctl unpause commodore && nothing_left
}
expect "a paused unit is resumed, and its state is checked" pause_unpause
armed_first() {
  reset
  touch "$work/hosts/core/no-timers"
  ! adapter stack_ctl stop commodore 2>/dev/null && unit core commodore running && [ "$(records)" = 0 ]
}
expect "a host that cannot arm the dead-man is not disturbed" armed_first
runner_gone() {
  local host
  for host in core edge; do
    reset
    adapter stack_ctl pause commodore && adapter stack_ctl stop edge && adapter netfault_start edge && adapter netfault_blackhole edge || return 1
    touch "$work/hosts/$host/unreachable"
    fire_deadman core && fire_deadman edge
    grep -REq 'down|paused' "$work"/hosts/*/u-* && return 1
    rules '*' | grep -q FW_ && return 1
  done
  return 0
}
expect "with the runner gone, the hosts' own timers restore units, pauses and firewall rules" runner_gone
fired_early() {
  reset
  adapter stack_ctl stop commodore || return 1
  fire_deadman core
  adapter stack_ctl start commodore 2>"$work/err" && return 1
  grep -q 'ended this fault before the scenario did' "$work/err" && nothing_left
}
expect "a dead-man that fired during the scenario fails the restore step" fired_early
restore_fails() {
  reset
  adapter stack_ctl stop commodore || return 1
  touch "$work/hosts/core/cannot-start"
  adapter stack_ctl start commodore 2>"$work/err" && return 1
  grep -q "NOT RESTORED: frameworks-commodore.service is stopped. Repair it with: ssh ops@core " "$work/err" && [ "$(records)" = 1 ] && [ "$(timers)" = 1 ] || return 1
  # The printed command is what an operator pastes.
  rm "$work/hosts/core/cannot-start"
  bash -c "$(sed -n 's/.*Repair it with: //p' "$work/err")" && unit core commodore running
}
expect "a failed restore stays recorded and armed, and its repair command works as printed" restore_fails

netfault_cycle() {
  reset
  adapter netfault_start edge && adapter netfault edge iptables -A FW_FAULT_OUT -p udp --dport 18029 -j DROP || return 1
  rules edge | grep -q 'udp --dport 18029 -j DROP' || return 1
  # The runner's SSH port and the mesh carrier leave before the scenario's rules.
  jq -e '.FW_FAULT_GATE_IN == ["-p tcp --dport 2222 -j RETURN","-p udp --dport 51820 -j RETURN","-j FW_FAULT_IN"] and .INPUT == ["-j FW_FAULT_GATE_IN"]' \
    "$work/hosts/edge/iptables.json" >/dev/null || return 1
  adapter netfault_clear edge && ! rules edge | grep -q 18029 || return 1
  adapter netfault_blackhole edge && jq -e '.FW_FAULT_OUT == ["! -o lo -j DROP"]' "$work/hosts/edge/ip6tables.json" >/dev/null &&
    adapter netfault_stop edge && nothing_left && adapter netfault_start edge && adapter netfault_stop edge && nothing_left
}
expect "network faults keep the runner's SSH port open and are lifted completely, in both families" netfault_cycle
shared_host() { reset; adapter netfault_start commodore && ! adapter netfault_blackhole commodore 2>/dev/null && adapter netfault_stop commodore && nothing_left; }
expect "a host shared with databases is never black-holed" shared_host
unarmed_rules() { reset; ! adapter netfault edge iptables -A OUTPUT -j DROP 2>/dev/null && [ -z "$(rules edge)" ]; }
expect "no rule is set without netfault_start's dead-man" unarmed_rules
mail_fault() {
  reset
  adapter mail_fault_start && rules core | grep -q -- '--dport 587 .*-j REJECT' && [ "$(timers)" = 1 ] && adapter mail_fault_stop && nothing_left
}
expect "the SMTP fault is lifted and has a dead-man" mail_fault
replica_urls() {
  local urls rc=0
  reset
  urls=$(STACK_FOGHORN_A_SERVICES=foghorn-eu STACK_FOGHORN_B_SERVICES=none adapter foghorn_replica_urls a) || rc=1
  # shellcheck disable=SC2046 # one PID per word
  kill $(cat "$work/hosts/forward-pids") 2>/dev/null
  [ "$rc" = 0 ] && [ "$(grep -c '^http://127.0.0.1:[0-9]*$' <<<"$urls")" = 2 ] || return 1
  [ "$(sed -n 1p <<<"$urls")" = "http://$(cut -d: -f1,2 "$work/hosts/eu1/forwards")" ] &&
    [ "$(sed -n 2p <<<"$urls")" = "http://$(cut -d: -f1,2 "$work/hosts/eu2/forwards")" ] &&
    grep -q ':127.0.0.1:18008$' "$work/hosts/eu1/forwards"
}
expect "each Foghorn replica gets an SSH forward to its own port, in replica order" replica_urls
replica_by_address() {
  reset
  echo 'ahosts mesh-2 10.8.0.2' | tee "$work/hosts/eu1/names" >"$work/hosts/eu2/names"
  echo '3: wg0    inet 10.8.0.22/24 scope global wg0' >"$work/hosts/eu1/addresses"
  echo '3: wg0    inet 10.8.0.2/24 scope global wg0' >"$work/hosts/eu2/addresses"
  [ "$(adapter replica_at mesh-2 foghorn-eu)" = foghorn-eu@2 ] && ! adapter replica_at mesh-9 foghorn-eu && ! adapter replica_at 'x;id' foghorn-eu
}
expect "Quartermaster's advertised host is mapped to the replica that has the address" replica_by_address
edge_facts() {
  reset
  echo 'NODE_ID="edge-node-eu"' >"$work/hosts/edge/helmsman.env"
  printf '%s\n' 'ahosts objects.example.net 192.0.2.7' 'ahostsv6 objects.example.net 2001:db8::7' 'ahostsv6 objects.example.net ::ffff:192.0.2.7' >"$work/hosts/edge/names"
  [ "$(adapter edge_node_id edge)" = edge-node-eu ] &&
    [ "$(STACK_S3_ENDPOINT=https://objects.example.net adapter object_store_addresses edge | tr '\n' ' ')" = '192.0.2.7 2001:db8::7 ' ] &&
    ! STACK_S3_ENDPOINT='' adapter object_store_addresses edge 2>/dev/null
}
expect "an edge's node ID and its object store addresses are read on the edge" edge_facts
as_root() {
  reset
  # shellcheck disable=SC2016 # the host's shell expands it
  [ "$(adapter stack_exec_root edge sh -c 'printf "%s|" "$1$2" "$3"' _ ab cd 'it'"'"'s one')" = "abcd|it's one|" ] || return 1
  ! BRIDGE_URL=https://bridge.frameworks.network adapter stack_exec_root edge touch "$work/touched" 2>/dev/null && [ ! -e "$work/touched" ]
}
expect "stack_exec_root keeps its words and runs only on staging" as_root
# The recorded remote line runs again with the process's environment in a file,
# since this machine may have no /proc.
unit_environment() {
  reset
  local line
  printf 'A=1\0MEDIA_AUTHORITY_CELL_ID=media-us\0XMEDIA_AUTHORITY_CELL_ID=no\0' >"$work/environ"
  adapter service_env foghorn-eu MEDIA_AUTHORITY_CELL_ID >/dev/null 2>&1
  line=$(grep MainPID "$work/hosts/eu1/calls") || return 1
  line=$(sed 's|/proc/.*/environ|'"$work/environ"'|' <<<"$line")
  [ "$(PATH="$work/host-bin:$PATH" sh -c "$line")" = media-us ] && ! adapter service_env foghorn-eu 'X;id' 2>/dev/null
}
expect "service_env reads one variable of the running process" unit_environment
refused_elsewhere() {
  local action
  reset
  for action in 'stack_ctl stop commodore' 'stack_ctl restart commodore' 'stack_ctl pause commodore' 'helmsman_ctl stop edge' 'netfault_start edge' mail_fault_start; do
    # shellcheck disable=SC2086
    BRIDGE_URL=https://bridge.frameworks.network adapter $action 2>"$work/err" && return 1
    grep -q 'refused: disruptive actions run only on the staging cluster' "$work/err" || return 1
  done
  ! ls "$work"/hosts/*/calls >/dev/null 2>&1
}
expect "off the staging cluster every disruptive action is refused before any SSH" refused_elsewhere

# ---- the run ------------------------------------------------------------------
cat >"$work/run-one" <<'EOF2'
#!/usr/bin/env bash
echo "$2" >>"$STACK_STATE_DIR/ran"
bash "$3"
EOF2
export STACK_RUN_ONE="$work/run-one" STACK_RELEASE_JOURNAL="$work/release-journal"
scenario() { # scenario <name>: body on stdin; adds it to the jobs
  { printf 'blocked() { :; }\n. %q\n' "$here/staging-adapter.sh"; cat; } >"$work/$1.sh"
  printf '%s\t%s\n' "$1" "$work/$1.sh" >>"$work/jobs"
}
run_disruptive() { bash "$here/run-disruptive.sh" "$work/jobs" >"$work/out" 2>&1; }
ran() { [ "$(tr '\n' ' ' <"$work/state/ran" 2>/dev/null)" = "$1" ]; }

cleans_up_after() {
  reset
  : >"$work/jobs"
  echo 'stack_ctl stop commodore; netfault_start edge; netfault_blackhole edge; exit 1' | scenario first
  echo 'stack_running commodore && echo second-saw-commodore' | scenario second
  run_disruptive && ran 'first second ' && grep -q second-saw-commodore "$work/out" && nothing_left
}
expect "what a failing scenario leaves broken is restored before the next one starts" cleans_up_after
stops_when_broken() {
  local rc
  reset
  : >"$work/jobs"
  # shellcheck disable=SC2016
  echo 'stack_ctl stop commodore; touch "$HOSTS/core/cannot-start"' | scenario first
  echo : | scenario second
  run_disruptive
  rc=$?
  [ "$rc" = 3 ] && ran 'first ' && grep -q 'first left the target broken' "$work/state/disruptive-stopped" &&
    grep -q 'ops@core: frameworks-commodore is not running. Repair: ssh ops@core ' "$work/state/disruptive-stopped"
}
expect "a failed restore stops the run, naming what is broken and its repair" stops_when_broken
gate_sees() { # gate_sees <text> <command that breaks something behind the adapter's back>
  reset
  : >"$work/jobs"
  echo "$2" | scenario first
  echo : | scenario second
  run_disruptive
  [ "$?" = 3 ] && ran 'first ' && grep -qF "$1" "$work/state/disruptive-stopped"
}
# shellcheck disable=SC2016
{
  expect "the gate sees an edge unit that is down" gate_sees 'frameworks-caddy is not running' 'echo down >"$HOSTS/edge/u-frameworks-caddy.service"'
  expect "the gate sees a paused service" gate_sees 'frameworks-foghorn is paused' 'echo paused >"$HOSTS/eu2/u-frameworks-foghorn.service"'
  expect "the gate sees a stopped container and prints its repair" gate_sees "docker start frameworks-chartroom" 'echo "exited unhealthy" >"$HOSTS/eu1/c-frameworks-chartroom"'
  expect "the gate sees an unhealthy container" gate_sees 'frameworks-chartroom is unhealthy' 'echo "running unhealthy" >"$HOSTS/eu1/c-frameworks-chartroom"'
  expect "the gate sees a paused container" gate_sees 'docker unpause frameworks-metabase' 'echo "paused " >"$HOSTS/core/c-frameworks-metabase"'
  expect "the gate sees a container that is gone" gate_sees 'frameworks-metabase has neither a systemd unit nor a container' 'rm "$HOSTS/core/c-frameworks-metabase"'
  expect "the gate sees a unit that is gone" gate_sees 'frameworks-commodore has neither a systemd unit nor a container' 'rm "$HOSTS/core/u-frameworks-commodore.service"'
  expect "the gate sees nginx down and starts its own unit" gate_sees 'systemctl start nginx.service' 'echo down >"$HOSTS/eu1/u-nginx.service"'
  expect "the gate sees a database disk close to refusing writes" gate_sees 'ops@eu1: 3300 MiB free on the database disk; YugabyteDB refuses writes below 3000 MiB' 'echo "31950 3300" >"$HOSTS/eu1/disk"'
  expect "the gate uses the share of a large disk" gate_sees 'YugabyteDB refuses writes below 25600 MiB' 'echo "512000 26000" >"$HOSTS/eu1/disk"'
  expect "the gate sees a database disk it cannot read" gate_sees 'ops@eu1: the free space of the database disk cannot be read' 'rm "$HOSTS/eu1/disk"'
  expect "the gate sees leftover rules" gate_sees 'fault rules are left in ip6tables' 'HOST_DIR=$HOSTS/edge $HOST_BIN/ip6tables -N FW_FAULT_IN'
  expect "the gate sees an armed dead-man" gate_sees 'fw-stack-deadman-x.timer is still armed' 'echo true >"$HOSTS/core/timer-fw-stack-deadman-x"'
  expect "the gate sees an unreachable host" gate_sees 'ops@eu1 cannot be read over SSH' 'touch "$HOSTS/eu1/unreachable"'
  expect "the gate sees a dead public endpoint" gate_sees 'bridge.staging.frameworks.network/health does not answer' 'touch "$HOSTS/endpoints-down"'
  expect "the gate sees edges off their release" gate_sees 'edges have not converged' 'echo "{\"converged\":false}" >"$HOSTS/edges.json"'
  expect "the gate sees a changed release target and prints its repair" gate_sees 'target unpause --cluster-id eu --manifest' 'sed -i.bak "s/\"paused\":false/\"paused\":true/" "$HOSTS/targets.json"'
}
disk_check() ( # disk_check <expected status> <expected text>
  # shellcheck source=scripts/stack/staging-disk.sh
  . "$here/staging-disk.sh"
  out=$(staging_disk_check)
  [ "$?" = "$1" ] && [ "$out" = "$2" ]
)
disk_checks() {
  reset
  disk_check 0 '' || return 1
  echo '31950 3300' >"$work/hosts/eu1/disk"
  disk_check 1 'ops@eu1: 3300 MiB free on the database disk; YugabyteDB refuses writes below 3000 MiB. Free space on it, or wait for old data to expire' || return 1
  rm "$work/hosts/eu1/disk"
  disk_check 1 'ops@eu1: the free space of the database disk cannot be read' || return 1
  echo '31950 9000' >"$work/hosts/eu1/disk"
  touch "$work/hosts/core/unreachable"
  disk_check 1 'ops@core cannot be read over SSH'
}
expect "the run's start and the sweep check every host's database disk" disk_checks
unhealthy_before() {
  local rc
  reset
  : >"$work/jobs"
  echo : | scenario first
  echo down >"$work/hosts/core/u-frameworks-commodore.service"
  run_disruptive
  rc=$?
  [ "$rc" = 2 ] && [ ! -e "$work/state/ran" ]
}
expect "an unhealthy target runs no disruptive scenario" unhealthy_before
killed_during_a_roll() {
  local rc
  reset
  : >"$work/jobs"
  echo : | scenario first
  sed 's/"v1"/"v0"/' "$work/hosts/targets.json" >"$STACK_RELEASE_JOURNAL"
  run_disruptive
  rc=$?
  [ "$rc" = 2 ] && [ ! -e "$work/state/ran" ] && grep -q 'Repair: .*target set --cluster-id eu .*--version v0 ' "$work/state/disruptive-stopped" || return 1
  cp "$work/hosts/targets.json" "$STACK_RELEASE_JOURNAL"
  run_disruptive && ran 'first ' && [ ! -e "$STACK_RELEASE_JOURNAL" ]
}
expect "targets a killed run left changed stop the next run until they are back" killed_during_a_roll
run_refused() {
  local rc
  reset
  : >"$work/jobs"
  echo : | scenario first
  EDGE_A_HOST=edge.frameworks.network run_disruptive
  rc=$?
  [ "$rc" = 2 ] && [ ! -e "$work/state/ran" ] && ! ls "$work"/hosts/*/calls >/dev/null 2>&1
}
expect "a target that is not staging runs no disruptive scenario" run_refused
leftover_processes() {
  reset
  : >"$work/jobs"
  echo 'sleep 300 & echo $! >"$STACK_STATE_DIR/leftover"' | scenario first
  run_disruptive && sleep 0.3 && ! kill -0 "$(cat "$work/state/leftover")" 2>/dev/null
}
expect "a process a scenario leaves running ends with it" leftover_processes
interrupted() { # interrupted <signal> <exit status>
  local pid rc
  reset
  : >"$work/jobs"
  # shellcheck disable=SC2016
  echo 'trap "stack_ctl start commodore; touch $STACK_STATE_DIR/own-trap" EXIT; stack_ctl stop commodore; netfault_start edge; touch "$STACK_STATE_DIR/faulted"; sleep 300' | scenario first
  echo : | scenario second
  # A shell cannot trap a signal it was started with ignored: INT in a
  # background command, HUP under nohup or a job queue.
  python3 -c 'import os, signal, sys
signal.signal(signal.SIGINT, signal.default_int_handler)
signal.signal(signal.SIGHUP, signal.SIG_DFL)
os.execvp("bash", ["bash"] + sys.argv[1:])' "$here/run-disruptive.sh" "$work/jobs" >"$work/out" 2>&1 &
  pid=$!
  for _ in $(seq 100); do [ -e "$work/state/faulted" ] && break; sleep 0.2; done
  kill -"$1" "$pid"
  wait "$pid"
  rc=$?
  [ "$rc" = "$2" ] && ran 'first ' && [ -e "$work/state/own-trap" ] && nothing_left
}
expect "TERM lets the scenario's own trap run, then restores the rest" interrupted TERM 143
expect "HUP (a dropped terminal) does the same" interrupted HUP 143
expect "INT does the same" interrupted INT 130
restore_later() {
  reset
  adapter stack_ctl stop commodore && adapter netfault_start edge || return 1
  bash "$here/run-disruptive.sh" restore "$work/state/faults" >/dev/null 2>&1 && nothing_left
}
expect "a killed run's faults can be lifted from its evidence directory" restore_later

if [ "$failures" -gt 0 ]; then
  echo "staging fault checks: $failures failed"
  exit 1
fi
echo "staging fault checks: ok"
