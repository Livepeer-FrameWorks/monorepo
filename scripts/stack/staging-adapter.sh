#!/usr/bin/env bash
# Native staging transport for the same scenario scripts. The service map
# (written by `frameworks cluster stack-target`) has one pipe-separated row per
# service replica:
#   scenario-service|ssh-target|systemd-unit
# For example: foghorn-eu|ops@10.0.0.17|frameworks-foghorn.service
#
# A name selects all of a service's rows. "<service>@2" is its second replica,
# and "edge:helmsman" one unit of an edge bundle.
#
# Whatever disturbs a host goes through staging-faults.sh, which refuses any
# target but the staging cluster and arms the restore on the host first.
# shellcheck source=scripts/stack/staging-faults.sh
. "${STACK_LIB_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}/staging-faults.sh"

staging_targets() {
  local service=$1 name unit='' replica='' row
  name=$service
  case "$name" in *@*) replica=${name##*@} name=${name%@*} ;; esac
  case "$name" in *:*) unit="frameworks-${name##*:}.service" name=${name%:*} ;; esac
  [ -s "${STAGING_SERVICE_MAP_FILE:-}" ] || return 1
  row=$(awk -F '|' -v name="$name" -v unit="$unit" -v replica="$replica" '
    $1 == name && (unit == "" || $3 == unit) && (replica == "" || ++n == replica + 0) { print $2 "|" $3 }' "$STAGING_SERVICE_MAP_FILE")
  [ -n "$row" ] || { echo "staging service has no host mapping: $service" >&2; return 1; }
  printf '%s\n' "$row"
}

# service_replicas <service>...: one name per replica of each service, for a
# scenario that acts on them one by one.
service_replicas() {
  local service rows n
  for service in "$@"; do
    rows=$(staging_targets "$service") || return 1
    n=$(printf '%s\n' "$rows" | wc -l)
    seq -f "$service@%.0f" "$((n))"
  done
}

staging_target() {
  local targets
  targets=$(staging_targets "$1") || return 1
  printf '%s\n' "${targets%%$'\n'*}"
}

# pg <db> <sql> / ch <sql>: the same read-only queries as on the stack, run
# over SSH with the credentials of the service that owns the database.
pg() { printf '%s' "$2" | bash "$STACK_LIB_DIR/staging-access.sh" pg "$1" 2>/dev/null; }

# need: psql runs on the target's client host (staging-access.sh), so the runner
# needs only ssh for it.
need() {
  local tool
  for tool in "$@"; do
    [ "$tool" = psql ] && tool=ssh
    command -v "$tool" >/dev/null 2>&1 || { blocked "stack-runner lacks $tool"; return 1; }
  done
}
ch() { printf '%s' "$1" | bash "$STACK_LIB_DIR/staging-access.sh" ch; }

stack_services() {
  [ -s "${STAGING_SERVICE_MAP_FILE:-}" ] || return 1
  awk -F '|' 'NF == 3 && $1 !~ /^#/ && !seen[$1]++ { print $1 }' "$STAGING_SERVICE_MAP_FILE"
}

# journal_since <since>: a scenario's --since as journalctl takes it. A bare
# duration ("10m", "that long ago" to docker compose logs) needs a sign.
journal_since() {
  if [[ "$1" =~ ^[0-9]+(s|m|h|min)$ ]]; then printf -- '-%s' "$1"; else printf '%s' "$1"; fi
}

stack_logs() {
  local since='' service targets target host unit
  if [ "${1:-}" = --since ]; then since=$(journal_since "$2"); shift 2; fi
  service=${1:-}
  targets=$(staging_targets "$service") || return 1
  while IFS= read -r target; do
    host=${target%%|*}; unit=${target#*|}
    if [ -n "$since" ]; then
      ssh -n -o BatchMode=yes "$host" journalctl --no-pager --output=cat --unit "$unit" --since "$since" || return 1
    else
      ssh -n -o BatchMode=yes "$host" journalctl --no-pager --output=cat --unit "$unit" || return 1
    fi
  done <<<"$targets"
}

logs_since() {
  local since=$1 service
  shift
  for service in "$@"; do stack_logs --since "$since" "$service" || return 1; done
}

# stack_ctl <action> <service>...: on every replica at once, since a Go service
# drains for over a minute before it stops. Every replica is attempted; the
# result is that of the worst one.
stack_ctl() {
  local action=$1 service rows targets='' target pid status=0
  local -a pids=()
  shift
  case "$action" in
    start | stop | restart | kill | pause | unpause) ;;
    *) echo "unsupported staging service action: $action" >&2; return 2 ;;
  esac
  for service in "$@"; do
    rows=$(staging_targets "$service") || return 1
    targets+="$rows"$'\n'
  done
  staging_disruption_allowed || return 1
  while IFS= read -r target; do
    [ -n "$target" ] || continue
    case "$action" in
      stop | kill | pause) staging_unit_fault "$action" "${target%%|*}" "${target#*|}" & ;;
      *) staging_unit_start "$action" "${target%%|*}" "${target#*|}" & ;;
    esac
    pids+=("$!")
  done <<<"$targets"
  for pid in ${pids[@]+"${pids[@]}"}; do wait "$pid" || status=1; done
  return "$status"
}
helmsman_ctl() { stack_ctl "$1" "$2:helmsman"; }
helmsman_logs_of() { printf '%s\n' "$1:helmsman"; }

stack_exec() {
  local target host command
  target=$(staging_target "$1") || return 1
  host=${target%%|*}
  shift
  printf -v command '%q ' "$@"
  ssh -o BatchMode=yes "$host" "bash -lc $(printf '%q' "$command")"
}

# stack_exec_root <service> <command...>: as root on the host of the service's
# first replica.
stack_exec_root() {
  local target word command=''
  target=$(staging_target "$1") || return 1
  shift
  staging_disruption_allowed || return 1
  for word in "$@"; do command+="$(shell_quote "$word") "; done
  staging_root "${target%%|*}" "$command"
}

# service_env <service> <NAME>: from the running process, whose unit reads its
# environment from files only root may open.
service_env() {
  local target
  case "$2" in '' | *[!A-Z0-9_]*) return 2 ;; esac
  target=$(staging_target "$1") || return 1
  # shellcheck disable=SC2016 # the host's shell expands it
  staging_root "${target%%|*}" 'tr "\\000" "\\n" <"/proc/$(systemctl show --property=MainPID --value "$1")/environ" | sed -n "s/^$2=//p"' "${target#*|}" "$2"
}

edge_node_id() {
  local target
  target=$(staging_target "$1") || return 1
  staging_root "${target%%|*}" 'sed -n "s/^NODE_ID=//p" /etc/frameworks/helmsman.env' | tr -d "\"'\r"
}

# foghorn_replica_urls <a|b>: the cell's public name balances over its
# replicas, so each one is reached through an SSH forward to its own HTTP
# port. The forwards end with the scenario: run-disruptive.sh ends whatever is
# left in the scenario's process group.
foghorn_replica_urls() {
  local services=$STACK_FOGHORN_A_SERVICES service replicas rows='' row port url
  [ "$1" = b ] && services=$STACK_FOGHORN_B_SERVICES
  # shellcheck disable=SC2086 # one word per service
  replicas=$(service_replicas $services) || return 1
  for service in $replicas; do
    row=$(staging_target "$service") || return 1
    port=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])') || return 1
    ssh -n -N -o BatchMode=yes -o ConnectTimeout=10 -o ExitOnForwardFailure=yes -o ServerAliveInterval=15 \
      -L "127.0.0.1:$port:127.0.0.1:${STACK_FOGHORN_HTTP_PORT:-18008}" "${row%%|*}" >/dev/null 2>&1 &
    rows+="http://127.0.0.1:$port"$'\n'
  done
  for url in $rows; do
    for _ in $(seq 20); do
      curl -s -m 5 -o /dev/null "$url/health" && continue 2
      sleep 0.5
    done
    echo "no answer from a Foghorn replica of cell $1 over its SSH forward" >&2
    return 1
  done
  printf '%s' "$rows"
}

# replica_at <advertise host> <service>...: the replica whose host has that address.
replica_at() {
  local address=$1 replica replicas target
  shift
  case "$address" in '' | *[!A-Za-z0-9.:-]*) return 1 ;; esac
  replicas=$(service_replicas "$@") || return 1
  for replica in $replicas; do
    target=$(staging_target "$replica") || return 1
    # The host's own resolver turns a mesh name into its address.
    if ssh -n -o BatchMode=yes "${target%%|*}" "a=\$(getent ahosts $address | awk 'NR == 1 { print \$1 }'); [ -n \"\$a\" ] && ip -o addr show | grep -qF \" \$a/\""; then
      printf '%s\n' "$replica"
      return 0
    fi
  done
  return 1
}

# object_store_addresses <edge service>: every address the edge resolves the
# object store's name to, over several lookups.
object_store_addresses() {
  local host=${STACK_S3_ENDPOINT#*://}
  host=${host%%[:/]*}
  case "$host" in '' | *[!A-Za-z0-9.-]*) echo 'the target names no object store (STACK_S3_ENDPOINT)' >&2; return 1 ;; esac
  stack_exec "$1" sh -c "for i in 1 2 3; do getent ahosts $host; getent ahostsv6 $host; sleep 1; done" | awk '$1 !~ /^::ffff:/ && !seen[$1]++ { print $1 }'
}

# A deployed edge keeps its Mist API login in a file only its service users can
# read, and the access map has no row for it.
mist_api() {
  echo "a deployed target gives no Mist API login for $1" >&2
  return 2
}

stack_started_at() {
  local target host unit
  target=$(staging_target "$1") || return 1
  host=${target%%|*}; unit=${target#*|}
  ssh -o BatchMode=yes "$host" systemctl show --property=ExecMainStartTimestampMonotonic --value "$unit"
}

stack_service_exists() { staging_target "$1" >/dev/null; }
stack_running() {
  local targets target
  targets=$(staging_targets "$1") || return 1
  while IFS= read -r target; do
    ssh -n -o BatchMode=yes "${target%%|*}" systemctl is-active --quiet "${target#*|}" || return 1
  done <<<"$targets"
}
stack_healthy() { stack_running "$1"; }
stack_replica_count() {
  stack_services | grep -Ec "^$1(-[0-9]+)?$" || true
}

netfault_start() { # netfault_start <service>: on the host of its first replica
  local target what
  target=$(staging_target "$1") || return 1
  what="FW_FAULT firewall rules on the host of $1"
  staging_net_open "${target%%|*}" "$what"
}
# netfault <service> <command...>: runs as root on the host. Needs netfault_start.
netfault() {
  local target host word command=''
  target=$(staging_target "$1") || return 1
  host=${target%%|*}
  shift
  staging_fault_is_open "$host" net || { echo "netfault_start did not run for $host" >&2; return 1; }
  for word in "$@"; do command+="$(shell_quote "$word") "; done
  staging_root "$host" "$command"
}
netfault_clear() { netfault "$1" sh -c 'iptables -w -F FW_FAULT_IN && iptables -w -F FW_FAULT_OUT && { ! ip6tables -w -S FW_FAULT_IN >/dev/null 2>&1 || { ip6tables -w -F FW_FAULT_IN && ip6tables -w -F FW_FAULT_OUT; }; }'; }
# netfault_blackhole <service>: everything off loopback but the runner's SSH
# port. Only an edge has its host to itself: on the other hosts it would cut
# the databases, brokers and services that share them.
netfault_blackhole() {
  local target
  target=$(staging_target "$1") || return 1
  case "${target#*|}" in
    frameworks-helmsman.service | frameworks-mistserver.service | frameworks-caddy.service) ;;
    *) blocked "$1 shares its staging host with databases and brokers, which a black hole would cut too"; return 1 ;;
  esac
  netfault "$1" sh -c 'for t in iptables ip6tables; do
      [ "$t" = iptables ] || ip6tables -w -S FW_FAULT_IN >/dev/null 2>&1 || continue
      "$t" -w -A FW_FAULT_IN ! -i lo -j DROP && "$t" -w -A FW_FAULT_OUT ! -o lo -j DROP || exit 1
    done'
}
netfault_partition() {
  blocked "a staging host is shared by several services, so $1 cannot be partitioned alone"
  return 1
}
netfault_stop() {
  local target
  target=$(staging_target "$1") || return 1
  staging_fault_close "${target%%|*}" net
}

log_json_at() {
  local since filter=$2 service targets target host unit
  since=$(journal_since "$1")
  shift 2
  for service in "$@"; do
    targets=$(staging_targets "$service") || return 1
    while IFS= read -r target; do
      host=${target%%|*}; unit=${target#*|}
      ssh -n -o BatchMode=yes "$host" journalctl --no-pager --output=json --unit "$unit" --since "$since" || return 1
    done <<<"$targets"
  done | jq -Rrc 'fromjson? | .__REALTIME_TIMESTAMP as $stamp | .MESSAGE | fromjson? | objects |
    ($stamp | tonumber) as $micros |
    .at = (($micros / 1000000 | floor | strftime("%Y-%m-%dT%H:%M:%S")) + "." +
      (("000000" + (($micros % 1000000) | tostring))[-6:]) + "Z")' |
    jq -rc "$filter"
}

# mail_fault_start: Commodore's host refuses outgoing SMTP.
mail_fault_start() {
  local port=${STACK_SMTP_PORT:-} target rule tool restore='' verify=true action='set -e'
  case "$port" in '' | *[!0-9]*) echo 'staging SMTP fault needs STACK_SMTP_PORT' >&2; return 2 ;; esac
  target=$(staging_target commodore) || return 1
  rule="OUTPUT -p tcp --dport $port -m comment --comment FW_SMOKE_SMTP -j REJECT"
  for tool in iptables ip6tables; do
    restore+="$tool -w -D $rule 2>/dev/null; "
    verify+=" && ! $tool -w -C $rule 2>/dev/null"
    action+="; if command -v $tool >/dev/null; then $tool -w -I $rule; fi"
  done
  staging_fault_open "${target%%|*}" smtp "outgoing SMTP (port $port) is refused on Commodore's host" "${restore}true" "$verify" "$action"
}

mail_fault_stop() {
  local target
  target=$(staging_target commodore) || return 1
  staging_fault_close "${target%%|*}" smtp
}
