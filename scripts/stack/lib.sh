#!/usr/bin/env bash
# Shared helpers for the production-shaped stack scenarios (PLAN_TEST_HARDENING.md).
# Scenarios source only this file; the runner supplies the endpoint map.
#
# Result lines: PASS / FAIL / BLOCKED. BLOCKED means the stack lacks something
# the check needs (a tool, a service, fault-injection access); it is never a
# product verdict. A scenario exits 1 when anything FAILed, 2 when nothing
# failed but something was BLOCKED, and 0 otherwise.
set -uo pipefail

STACK_LIB_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# endpoints.sh holds the compose stack's in-network names; a deployed target's
# endpoints come from the runner's environment (verify-target.sh).
if [ "${STACK_TARGET:-stack}" = staging ]; then
  stack_endpoints_file=${STACK_ENDPOINTS_FILE:-}
else
  stack_endpoints_file=${STACK_ENDPOINTS_FILE:-$STACK_LIB_DIR/endpoints.sh}
fi
if [ -n "$stack_endpoints_file" ] && [ -f "$stack_endpoints_file" ]; then
  # shellcheck source=/dev/null
  . "$stack_endpoints_file"
fi

# Contract defaults; endpoints.sh overrides any of them.
: "${BRIDGE_URL:=http://bridge:18000}"
: "${CHANDLER_URL:=http://chandler:18020}"
: "${BRIDGE_WS_URL:=${BRIDGE_URL/http/ws}/graphql/ws}"
: "${FOGHORN_A_URLS:=http://foghorn:18008 http://foghorn-2:18018}"
: "${FOGHORN_B_URLS:=http://foghorn-b:18008 http://foghorn-b-2:18008}"
: "${EDGE_A_HOST:=edge-node-1.demo-media.frameworks.network}"
: "${EDGE_B_HOST:=edge-node-b.demo-media-us.frameworks.network}"
: "${EDGE_A_RTMP:=rtmp://$EDGE_A_HOST:1935/live}"
: "${EDGE_B_RTMP:=rtmp://$EDGE_B_HOST:1935/live}"
# An edge's public playback base, as its EDGE_PUBLIC_URL advertises it.
: "${EDGE_A_URL:=https://$EDGE_A_HOST/view}"
: "${EDGE_B_URL:=https://$EDGE_B_HOST/view}"
# Foghorn replica service names per cell, for log reads and service control. A deployed
# target names its own (STACK_FOGHORN_A_SERVICES); these defaults are the compose stack's.
read -r -a FOGHORN_A_SERVICES <<<"${STACK_FOGHORN_A_SERVICES:-foghorn foghorn-2}"
read -r -a FOGHORN_B_SERVICES <<<"${STACK_FOGHORN_B_SERVICES:-foghorn-b foghorn-b-2}"
# shellcheck disable=SC2034 # read by the scenarios that source this file
FOGHORN_SERVICES=("${FOGHORN_A_SERVICES[@]}" "${FOGHORN_B_SERVICES[@]}")
# Every replica of the central services. A deployed target's service map lists
# all replicas under the service's name.
if [ "${STACK_TARGET:-stack}" = staging ]; then
  COMMODORES=(commodore) QUARTERMASTERS=(quartermaster)
else
  COMMODORES=(commodore commodore-2) QUARTERMASTERS=(quartermaster quartermaster-2)
fi
# shellcheck disable=SC2034 # read by the scenarios that source this file
CENTRAL_SERVICES=("${COMMODORES[@]}" "${QUARTERMASTERS[@]}")
: "${WEBHOOK_RECEIVER_URL:=http://webhook-receiver:18777}"
: "${WEBHOOK_TARGET_URL:=$WEBHOOK_RECEIVER_URL/hooks}"
RECEIVER_URL=$WEBHOOK_RECEIVER_URL
RECEIVER_HOOK_URL=$WEBHOOK_TARGET_URL
: "${MAILPIT_API_URL:=http://mailpit:8025/api/v1}"
export MAILPIT_API=${MAILPIT_API_URL%/api/v1}
: "${STACK_MAIL_MODE:=mailpit}"
: "${CLICKHOUSE_URL:=http://clickhouse:8123/?user=${CLICKHOUSE_USER:-default}&password=${CLICKHOUSE_PASSWORD:-}}"
: "${PG_HOST:=postgres}"
: "${PG_PORT:=5432}"
: "${FOGHORN_A_DB:=foghorn}"
: "${FOGHORN_B_DB:=foghorn_b}"
: "${STACK_API_TOKEN:=${DEMO_API_TOKEN:-fw_0000000000000000000000000000000000000000000000000000000000demo01}}"
: "${STACK_TENANT_ID:=${DEMO_TENANT_ID:-5eed517e-ba5e-da7a-517e-ba5eda7a0001}}"
: "${STACK_DEMO_EMAIL:=demo@frameworks.network}"
: "${STACK_DEMO_PASSWORD:=stack-demo-password}"
: "${STACK_LIVEPEER_GATEWAY_A:=${LIVEPEER_GATEWAY_A_SERVICE:-livepeer-gateway-a}}"
: "${STACK_LIVEPEER_GATEWAY_B:=livepeer-gateway-b}"
: "${FOGHORN_A_CLUSTER:=${CELL_A_CLUSTER:-}}"
: "${STACK_STATE_DIR:=/tmp/fw-stack}"
# Wildcard listeners an edge container has in the stack and not in production,
# as "<proto>/<port>" (sweep.py edge-listeners): Helmsman's 18007 binds every
# interface because scenario 32 posts Mist webhooks to it from the runner
# (production binds it to 127.0.0.1 through HELMSMAN_BIND_ADDR).
export STACK_SWEEP_EDGE_INTERNAL_PORTS="${STACK_SWEEP_EDGE_INTERNAL_PORTS-tcp/18007}"
mkdir -p "$STACK_STATE_DIR"

STACK_SCENARIO="$(basename "${0:-scenario}" .sh)"
PASS=0
FAIL=0
BLOCKED=0

ts() { date -u +%H:%M:%S; }
log() { printf '\n[%s %s] %s\n' "$STACK_SCENARIO" "$(ts)" "$*"; }
pass() { PASS=$((PASS + 1)); printf 'PASS  %s: %s\n' "$STACK_SCENARIO" "$*"; }
fail() { FAIL=$((FAIL + 1)); printf 'FAIL  %s: %s\n' "$STACK_SCENARIO" "$*"; }
blocked() { BLOCKED=$((BLOCKED + 1)); printf 'BLOCKED  %s: %s\n' "$STACK_SCENARIO" "$*"; }
check() { # check <description> <command...>: one strict attempt
  local what=$1
  shift
  if "$@"; then pass "$what"; else fail "$what"; fi
}

# DVRChapterRef exposes state but lacks DVRChapter.playableNow. Reclaiming
# the source segments leaves the frozen chapter artifact playable.
PLAYABLE_CHAPTER='def playable: .state == "FINALIZED" or .state == "FROZEN" or .state == "RECLAIMED"; '

# json_has <json> <jq filter>: empty input never matches, since jq 1.6 (the
# runner's) exits 0 under -e when it reads nothing.
json_has() { [ -n "${1//[[:space:]]/}" ] && printf '%s' "$1" | jq -e "$2" >/dev/null 2>&1; }
finish() {
  printf '\n%s: PASS=%d FAIL=%d BLOCKED=%d\n' "$STACK_SCENARIO" "$PASS" "$FAIL" "$BLOCKED"
  [ "$FAIL" -gt 0 ] && exit 1
  [ "$BLOCKED" -gt 0 ] && exit 2
  exit 0
}
need() { # need <tool>...: BLOCKED when a tool is missing
  local tool
  for tool in "$@"; do
    command -v "$tool" >/dev/null 2>&1 || { blocked "stack-runner lacks $tool"; return 1; }
  done
}

ffmpeg_can_publish_srt() {
  "$1" -hide_banner -protocols 2>/dev/null | awk '
    $1 == "Output:" { output = 1 }
    output && $1 == "srt" { found = 1 }
    END { exit !found }
  '
}

need_srt_publisher() {
  local first candidate
  need ffmpeg || return 1
  ffmpeg_can_publish_srt ffmpeg && return 0
  first=$(command -v ffmpeg)
  # A minimal package can precede a full build. Pin only this scenario's
  # ffmpeg command, leaving other tools and explicit shell overrides alone.
  if [[ $(type -t ffmpeg) == file ]]; then
    while IFS= read -r candidate; do
      [[ $candidate != "$first" ]] || continue
      if ffmpeg_can_publish_srt "$candidate"; then
        hash -p "$candidate" ffmpeg || break
        log "using $candidate for SRT output"
        return 0
      fi
    done < <(type -ap ffmpeg)
  fi
  blocked "stack-runner FFmpeg at $first lacks SRT output support"
  return 1
}

playback_supports_dash() {
  "$1" -hide_banner -demuxers 2>/dev/null | awk '$2 == "dash" {found=1} END {exit !found}'
}

playback_supports_srt() {
  "$1" -hide_banner -protocols 2>/dev/null | awk '
    $1 == "Input:" { input = 1 }
    $1 == "Output:" { input = 0 }
    input && $1 == "srt" { found = 1 }
    END { exit !found }
  '
}

# timeout and child shells resolve both tools from PATH. Prefer a pair that
# can read every transport, keeping the other formats testable on lean builds.
select_playback_tools() {
  local candidate dir preferred=''
  while IFS= read -r candidate; do
    dir=${candidate%/*}
    [[ -x $dir/ffprobe ]] || continue
    playback_supports_dash "$candidate" && playback_supports_dash "$dir/ffprobe" || continue
    [[ -n $preferred ]] || preferred=$dir
    if playback_supports_srt "$candidate" && playback_supports_srt "$dir/ffprobe"; then
      preferred=$dir
      break
    fi
  done < <(type -ap ffmpeg)
  if [[ -n $preferred ]]; then
    export PATH="$preferred:$PATH"
    log "using FFmpeg and FFprobe from $preferred for playback"
  fi
}

# eventually <secs> <description> <command...>: a bounded wait for an eventual
# state. Returns 2 from the command to stop early with a refusal. Never use it
# for a correctness check that must hold on the first attempt.
eventually() {
  local deadline=$(($(date +%s) + $1)) what=$2 rc
  shift 2
  while true; do
    "$@"
    rc=$?
    [ "$rc" = 0 ] && { pass "$what"; return 0; }
    [ "$rc" = 2 ] && { fail "refused: $what"; return 1; }
    [ "$(date +%s)" -ge "$deadline" ] && { fail "timed out: $what"; return 1; }
    sleep 3
  done
}

# monotonic_ms prints a clock unaffected by wall-clock adjustments.
monotonic_ms() { python3 -c 'import time; print(time.monotonic_ns() // 1000000)'; }

# within_bound_since <start-ms> <secs> <description> <command...> includes all
# elapsed work after the captured response, as well as the successful attempt.
within_bound_since() {
  local deadline=$(($1 + $2 * 1000)) what=$3 now rc
  shift 3
  while true; do
    now=$(monotonic_ms) || return 1
    [ "$now" -lt "$deadline" ] || { fail "timed out: $what"; return 1; }
    "$@"
    rc=$?
    now=$(monotonic_ms) || return 1
    [ "$now" -lt "$deadline" ] || { fail "timed out: $what"; return 1; }
    [ "$rc" = 0 ] && { pass "$what"; return 0; }
    [ "$rc" = 2 ] && { fail "refused: $what"; return 1; }
    sleep 0.1
  done
}

# publisher_stopped_before_deadline rejects a session which could have ended
# because its finite publisher lifetime elapsed, even if the session is gone.
publisher_stopped_before_deadline() {
  local deadline=$1 now rc
  shift
  now=$(monotonic_ms) || return 1
  [ "$now" -lt "$deadline" ] || return 2
  "$@"
  rc=$?
  now=$(monotonic_ms) || return 1
  [ "$now" -lt "$deadline" ] || return 2
  return "$rc"
}

# ---- fault injection ----------------------------------------------------------

# stack_ctl <stop|start|restart|kill|pause|unpause> <service>...: acts on this
# stack's own compose project. Needs the docker CLI and socket in stack-runner;
# BLOCKED otherwise.
stack_ctl() {
  if ! command -v docker >/dev/null 2>&1 || [ ! -S /var/run/docker.sock ] || [ -z "${COMPOSE_PROJECT_NAME:-}" ]; then
    blocked "fault injection ($*) needs docker, /var/run/docker.sock and COMPOSE_PROJECT_NAME in stack-runner"
    return 1
  fi
  docker compose -p "$COMPOSE_PROJECT_NAME" "$@" >/dev/null 2>&1
}
# Leave the cleanup trap armed if Compose only restored part of a group.
stack_ctl_or_finish() {
  local before=$BLOCKED status
  stack_ctl "$@" && return 0
  status=$?
  if [ "$BLOCKED" = "$before" ]; then fail "$* exited with status $status"; fi
  finish
}
stack_exec() { # stack_exec <service> <command...>
  command -v docker >/dev/null 2>&1 && [ -S /var/run/docker.sock ] && [ -n "${COMPOSE_PROJECT_NAME:-}" ] || {
    blocked "exec in $1 needs docker access in stack-runner"
    return 1
  }
  local service=$1
  shift
  docker compose -p "$COMPOSE_PROJECT_NAME" exec -T "$service" "$@"
}
# service_replicas <service>...: a name per replica, which every function above
# takes. The stack's replicas are services of their own.
service_replicas() { printf '%s\n' "$@"; }
# helmsman_ctl <stop|start|restart> <edge service>: only the edge's Helmsman;
# its Mist and Caddy keep running.
helmsman_ctl() {
  local flag
  case "$1" in stop) flag="-wd -T 30000 -d" ;; start) flag=-u ;; restart) flag=-r ;; *) return 2 ;; esac
  # shellcheck disable=SC2086 # the flags are words
  stack_exec "$2" /command/s6-svc $flag /run/service/helmsman
}
# foghorn_replica_urls <a|b>: the base URL of each of the cell's Foghorn
# replicas, in the order of service_replicas over the cell's services.
foghorn_replica_urls() {
  local urls=$FOGHORN_A_URLS
  [ "$1" = b ] && urls=$FOGHORN_B_URLS
  tr -s ' ' '\n' <<<"$urls"
}
# replica_at <advertise host> <service>...: which replica of the services
# Quartermaster lists under that host.
replica_at() { stack_service_exists "$1" && printf '%s\n' "$1"; }
# edge_node_id <edge service>: the node ID its Helmsman runs under.
edge_node_id() { stack_exec "$1" printenv NODE_ID 2>/dev/null; }
# edge_on_node <node id>: the edge service that runs this node.
edge_on_node() {
  local service
  for service in "$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE"; do
    if [ "$(edge_node_id "$service")" = "$1" ]; then printf '%s\n' "$service"; return 0; fi
  done
  return 1
}
# stack_exec_root <service> <command...>: stack_exec with the rights of the
# service's own processes.
stack_exec_root() { stack_exec "$@"; }
# helmsman_logs_of <edge service>: the name whose log holds only that edge's
# Helmsman, for a reader that is in a hurry.
helmsman_logs_of() { printf '%s\n' "$1"; }
# object_store_addresses <edge service>: where that edge reaches the object
# store, one address a line.
object_store_addresses() { stack_ipv4 s3-proxy; }
# service_env <service> <NAME>: one variable of the running service's environment.
service_env() { stack_exec "$1" printenv "$2"; }
# push_target_host <a|b>: the cell's edge under a name every service of the
# target resolves, for a restream target.
push_target_host() {
  local service=$STACK_EDGE_A_SERVICE host=$EDGE_A_HOST
  [ "$1" = b ] && service=$STACK_EDGE_B_SERVICE host=$EDGE_B_HOST
  if [ "${STACK_TARGET:-stack}" = staging ]; then printf '%s\n' "$host"; else printf '%s\n' "$service"; fi
}
container_of() { docker compose -p "$COMPOSE_PROJECT_NAME" ps -q "$1" 2>/dev/null | head -1; } # container_of <service>
# mist_api <service> <command JSON>: the response of the edge's Mist to a
# logged-in command. Returns 2, which ends an eventually, when there is no login
# or Mist refuses it.
mist_api() { python3 "$STACK_LIB_DIR/mist_api.py" "$(container_of "$1")" "$2"; }
# mist_trigger_query <service>: the query, with its "?", that Helmsman put on
# the trigger URLs in this edge's Mist configuration, as a call that speaks for
# Mist needs it. Fails when there is none.
mist_trigger_query() {
  stack_exec "$1" sh -c "grep -o '/webhooks/mist/user_new?k=[A-Za-z0-9_-]*' /etc/frameworks/mistserver.conf | head -n 1 | grep -o '?k=..*'"
}
# runner_address: this runner's IPv4 address. A pull source names it literally,
# because Mist only connects to public addresses for a source's hostname.
runner_address() {
  local address
  address=$(getent ahostsv4 stack-runner | awk 'NR == 1 {print $1}')
  [ -n "$address" ] && printf '%s\n' "$address"
}
stack_service_exists() { [ -n "$(container_of "$1")" ]; }
stack_running() { [ "$(docker compose -p "$COMPOSE_PROJECT_NAME" ps --status running -q "$1" 2>/dev/null | wc -l | tr -d ' ')" -ge 1 ]; }
stack_healthy() { [ "$(docker inspect -f '{{.State.Health.Status}}' "$(container_of "$1")" 2>/dev/null)" = healthy ]; }
stack_replica_count() { getent ahostsv4 "$1" | awk '{print $1}' | sort -u | wc -l | tr -d ' '; }
# logs_since <since> <service>...: the services' logs from <since> (RFC 3339 UTC).
logs_since() {
  local since=$1
  shift
  docker compose -p "$COMPOSE_PROJECT_NAME" logs --no-color --no-log-prefix --since "$since" "$@" 2>/dev/null
}
utc_now() { date -u +%Y-%m-%dT%H:%M:%S.%NZ; }
# log_has <since> <pattern> <service...>: a service logged a matching line.
# The log is read whole before matching: under pipefail an early-exiting
# `grep -q` breaks the pipe of a large log and reads as "no match".
log_has() {
  local since=$1 pattern=$2 out
  shift 2
  out=$(logs_since "$since" "$@") || return 2
  printf '%s\n' "$out" | grep -E "$pattern" >/dev/null
}
# log_absent proves absence only after reading every requested service's log.
log_absent() {
  local since=$1 pattern=$2 out status=0
  shift 2
  out=$(logs_since "$since" "$@") || return 1
  printf '%s\n' "$out" | grep -E "$pattern" >/dev/null || status=$?
  [ "$status" = 1 ]
}
# log_json <since> <jq filter> <service...>: the service's JSON log lines through
# a filter; lines that are not JSON are skipped.
log_json() {
  local since=$1 filter=$2
  shift 2
  logs_since "$since" "$@" | jq -Rrc "fromjson? | $filter" 2>/dev/null
}
# log_runtime_json <since> <logical stream> <jq filter> <service...>: match
# exact legacy names or canonical publisher/relay bindings, not a shared prefix.
log_runtime_json() {
  local since=$1 internal=$2 filter=$3 quoted rows
  shift 3
  [ -n "$internal" ] || return 1
  quoted=$(jq -cn --arg internal "$internal" '$internal') || return 1
  rows=$(log_json "$since" "objects | $quoted as \$logical |
    .internal_name as \$runtime | select((\$runtime | type) == \"string\") |
    select(\$runtime == \$logical or \$runtime == (\"live+\" + \$logical) or \$runtime == (\"pull+\" + \$logical) or
      ([\"p\",\"r\"] | any(. as \$role |
        (\"live+\" + \$logical + \"_fw1\" + \$role + \"_\") as \$prefix |
        (\$runtime | startswith(\$prefix)) and
        (\$runtime | ltrimstr(\$prefix) |
          (test(\"^[a-f0-9]{32}$\") and . != \"00000000000000000000000000000000\"))))) |
    $filter" "$@") || return 1
  printf '%s\n' "$rows"
}
# log_json_at <since> <jq filter> <service...>: log_json with each line's
# receive time added as .at, from Docker at a fixed nanosecond width, so .at
# values order lines across services by string comparison. The services' own
# .time is whole seconds and cannot order events within a second.
log_json_at() {
  local since=$1 filter=$2
  shift 2
  docker compose -p "$COMPOSE_PROJECT_NAME" logs --no-color --no-log-prefix --timestamps --since "$since" "$@" 2>/dev/null |
    jq -Rrc "((capture(\"^(?<at>[^ ]+) (?<line>.*)\$\"))?) as \$l | \$l.line | fromjson? | objects | .at = \$l.at | $filter" 2>/dev/null
}

# Network faults on one service's network namespace. The edge bundle (Caddy,
# Mist, Helmsman) and its edge proxy share one namespace, so rules there act on
# the whole node while it keeps running, keeps its address and keeps its local
# (loopback) traffic. A helper container joined to that namespace with
# NET_ADMIN holds the tools; the rules live in their own chains (FW_FAULT_IN,
# FW_FAULT_OUT), so clearing them never touches Docker's own rules.
: "${STACK_NETFAULT_BASE:=alpine:3.22}"
: "${STACK_NETFAULT_IMAGE:=fw-stack-netfault:alpine3.22}"
netfault_name() { printf '%s-netfault-%s' "$COMPOSE_PROJECT_NAME" "$1"; }
# The tools are baked into a local image on the host network, with retries, so
# a fault test never depends on package mirrors being reachable from inside the
# service's namespace at that moment.
netfault_image() {
  local attempt
  docker image inspect "$STACK_NETFAULT_IMAGE" >/dev/null 2>&1 && return 0
  for attempt in 1 2 3; do
    printf 'FROM %s\nRUN apk add --no-cache iptables iproute2\n' "$STACK_NETFAULT_BASE" |
      docker build -q --network=host -t "$STACK_NETFAULT_IMAGE" - >/dev/null 2>&1 && return 0
    sleep $((attempt * 5))
  done
  return 1
}
netfault_start() { # netfault_start <service> [disposable-container]
  local cid name deadline
  command -v docker >/dev/null 2>&1 && [ -S /var/run/docker.sock ] && [ -n "${COMPOSE_PROJECT_NAME:-}" ] || {
    blocked "network faults on $1 need docker access in stack-runner"
    return 1
  }
  cid=${2:-}
  [ -n "$cid" ] || cid=$(container_of "$1")
  [ -n "$cid" ] || { blocked "no running container for $1"; return 1; }
  name=$(netfault_name "$1")
  docker rm -f "$name" >/dev/null 2>&1
  netfault_image || { blocked "could not build the network fault helper image $STACK_NETFAULT_IMAGE"; return 1; }
  docker run -d --name "$name" --net "container:$cid" --cap-add NET_ADMIN "$STACK_NETFAULT_IMAGE" sh -c '
    for c in IN OUT; do iptables -N FW_FAULT_$c || exit 1; done
    iptables -I INPUT -j FW_FAULT_IN && iptables -I OUTPUT -j FW_FAULT_OUT || exit 1
    touch /ready
    exec sleep infinity' >/dev/null || { blocked "could not start the network fault helper for $1"; return 1; }
  deadline=$(($(date +%s) + 120))
  until docker exec "$name" test -f /ready 2>/dev/null; do
    if [ "$(date +%s)" -ge "$deadline" ] || [ "$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null)" != true ]; then
      blocked "network fault helper for $1 not ready: $(docker logs "$name" 2>&1 | tail -3)"
      return 1
    fi
    sleep 1
  done
}
netfault() { # netfault <service> <command...>: runs in the helper, inside the service's namespace
  local name
  name=$(netfault_name "$1")
  shift
  docker exec "$name" "$@"
}
netfault_clear() { netfault "$1" sh -c 'iptables -F FW_FAULT_IN && iptables -F FW_FAULT_OUT'; }
# netfault_blackhole <service>: drops everything the service sends or receives
# off loopback, as a null-routed host does. DROP, never REJECT: no FIN, RST or
# ICMP reaches a peer, so its open connections go silent instead of failing,
# and the process keeps running with nobody told. Needs netfault_start.
netfault_blackhole() { netfault "$1" sh -c 'iptables -A FW_FAULT_IN ! -i lo -j DROP && iptables -A FW_FAULT_OUT ! -o lo -j DROP'; }
# netfault_partition <service> <address>...: a half-partitioned host. The
# service still exchanges traffic with the given addresses (its stores) and
# with loopback; everything else, its peers and monitoring included, is dropped
# both ways as by netfault_blackhole. Needs netfault_start.
netfault_partition() {
  local svc=$1
  shift
  [ "$#" -gt 0 ] || return 1
  netfault "$svc" sh -c 'for a in "$@"; do
      iptables -A FW_FAULT_IN -s "$a" -j ACCEPT && iptables -A FW_FAULT_OUT -d "$a" -j ACCEPT || exit 1
    done
    iptables -A FW_FAULT_IN ! -i lo -j DROP && iptables -A FW_FAULT_OUT ! -o lo -j DROP' sh "$@"
}
# stack_ipv4 <service>: the service container's address on the stack network,
# the client address Postgres sees for its sessions.
stack_ipv4() { docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' "$(container_of "$1")" 2>/dev/null | awk '{print $1}'; }
# advertise_host_of <service>: the advertise_host of the service's own
# Quartermaster rows. The first Quartermaster and Commodore replicas register
# as <service>-1, since their service name is also the second replica's alias
# (docker-compose.stack.yml); every other service registers its own name.
advertise_host_of() {
  case "$1" in
    quartermaster | commodore) echo "$1-1" ;;
    *) echo "$1" ;;
  esac
}
netfault_rules() { netfault "$1" sh -c 'iptables -S FW_FAULT_IN; iptables -S FW_FAULT_OUT' 2>/dev/null; }
netfault_stop() { # netfault_stop <service>: removes the rules, their chains and the helper
  local name
  name=$(netfault_name "$1")
  docker exec "$name" sh -c 'iptables -D INPUT -j FW_FAULT_IN; iptables -D OUTPUT -j FW_FAULT_OUT
    for c in IN OUT; do iptables -F FW_FAULT_$c; iptables -X FW_FAULT_$c; done' >/dev/null 2>&1
  docker rm -f "$name" >/dev/null 2>&1
  return 0
}

# ---- API -------------------------------------------------------------------

# gql <query> [variables-json] [token]: the response body. Bridge limits each
# tenant's requests per minute and answers 429 before the operation runs, so a
# refused request, a mutation as much as a read, is sent again after the wait
# the answer names (Retry-After, else its retry_after, else 5 s), within
# STACK_GQL_RATE_WAIT seconds in all (default 120). Scenarios of one tenant
# running side by side share its limit.
gql() {
  local data headers out code wait waited=0 attempt rc
  data=$(jq -cn --arg q "$1" --argjson v "${2:-{\}}" '{query:$q, variables:$v}')
  headers=$(mktemp "${TMPDIR:-/tmp}/fw-gql.XXXXXX")
  for attempt in 1 2 3 4 5 6 7 8; do
    out=$(curl -s -m 30 -D "$headers" -w '\n%{http_code}' "$BRIDGE_URL/graphql" -H "Authorization: Bearer ${3:-$STACK_API_TOKEN}" \
      -H 'Content-Type: application/json' --data "$data") || {
      rc=$?
      # A partial response can contain signed URLs. The mutation may have
      # committed, so neither expose the body nor replay the request.
      code=${out##*$'\n'}
      case "$code" in [0-9][0-9][0-9]) ;; *) code=unknown ;; esac
      printf 'gql: curl exit %d (HTTP %s, attempt %d)\n' "$rc" "$code" "$attempt" >&2
      rm -f "$headers"
      return "$rc"
    }
    code=${out##*$'\n'}
    out=${out%$'\n'*}
    [ "$code" = 429 ] && [ "$attempt" -lt 8 ] || break
    wait=$(awk -F': *' 'tolower($1) == "retry-after" {gsub(/\r/, "", $2); print $2}' "$headers")
    case $wait in '' | *[!0-9]*) wait=$(jq -r '.retry_after // empty' <<<"$out" 2>/dev/null) ;; esac
    case $wait in '' | *[!0-9]*) wait=5 ;; esac
    [ "$wait" -ge 1 ] || wait=1
    [ $((waited + wait)) -le "${STACK_GQL_RATE_WAIT:-120}" ] || break
    echo "gql: rate-limited (HTTP 429), sending again in ${wait}s" >&2
    sleep "$wait"
    waited=$((waited + wait))
  done
  rm -f "$headers"
  [ "$code" = 200 ] && [[ "$1" =~ ^[[:space:]]*mutation[^{]*\{[[:space:]]*(create|start|import|complete)[A-Z] ]] && ledger_own_response "$out"
  printf '%s' "$out"
}
# bot_fields: the behavioral bot-check fields Commodore requires when no
# Turnstile secret is configured (the stack has none), as a JSON object to merge
# into /auth/login and /auth/register bodies.
bot_fields() {
  local now=$(($(date +%s) * 1000))
  jq -cn --argjson shown $((now - 8000)) --argjson now "$now" \
    '{turnstile_token:"XXXX.DUMMY.TOKEN.XXXX", human_check:"human",
      behavior:({formShownAt:$shown, submittedAt:$now, mouse:true, typed:true}|tojson)}'
}
# terms_version: the Terms of Service version email sign-up must accept
# (TERMS_VERSION in packages/site-config), which register_account sends the way
# the register page's acceptance checkbox does.
terms_version() {
  sed -n 's/^export const TERMS_VERSION = "\(.*\)";$/\1/p' "$STACK_LIB_DIR/../../packages/site-config/index.ts"
}
# register_account <email> <password> <first_name> <last_name> [body_file]:
# posts an email registration and prints the final HTTP status; the final
# response body goes to body_file when one is given. Bridge admits five
# registrations per client address and then one per minute, so a scenario that
# creates more tenants waits out each 429's Retry-After like a real client.
# Every stack registration goes through here (test_lib.sh enforces it).
register_account() {
  local email=$1 password=$2 first=$3 last=$4 body=${5:-} headers code wait attempt
  headers=$(mktemp "${TMPDIR:-/tmp}/fw-register.XXXXXX")
  [ -n "$body" ] || body="$headers.body"
  for attempt in 1 2 3 4; do
    code=$(jq -cn --arg e "$email" --arg p "$password" --arg f "$first" --arg l "$last" --arg t "$(terms_version)" --argjson b "$(bot_fields)" \
      '{email:$e,password:$p,first_name:$f,last_name:$l,terms_version:$t}+$b' |
      curl -s -m 20 -o "$body" -D "$headers" -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/register")
    [ "$code" = 429 ] && [ "$attempt" -lt 4 ] || break
    wait=$(awk -F': *' 'tolower($1) == "retry-after" {gsub(/\r/, "", $2); print $2}' "$headers")
    case $wait in '' | *[!0-9]*) break ;; esac
    [ "$wait" -le 90 ] || break
    sleep "$wait"
  done
  # The tenant the registration created is this scenario's (owners.py).
  ledger_own tenant "$(jq -r '[.. | objects | .tenant_id? // empty] | first // empty' "$body" 2>/dev/null)"
  [ "$body" != "$headers.body" ] || rm -f "$body"
  rm -f "$headers"
  printf '%s\n' "$code"
}
# healthy_gateways <a|b>: how many Livepeer gateways assigned to the cell's
# cluster Quartermaster's discovery offers Foghorn: a healthy verdict younger
# than Quartermaster's own freshness bound (300 seconds unless configured). The
# poller rewrites an unchanged verdict only near that bound, so the time of the
# last check does not say when the gateway was last probed.
healthy_gateways() {
  local cluster=$CELL_A_CLUSTER stale
  [ "$1" = b ] && cluster=$CELL_B_CLUSTER
  stale=$(service_env quartermaster NAVIGATOR_DNS_HEALTH_STALE_SECONDS 2>/dev/null) || stale=''
  case "$stale" in '' | *[!0-9]*) stale=300 ;; esac
  pg quartermaster "SELECT count(DISTINCT si.id) FROM quartermaster.service_instances si
    JOIN quartermaster.service_cluster_assignments sca ON sca.service_instance_id = si.id AND sca.is_active
    WHERE si.service_id = 'livepeer-gateway' AND sca.cluster_id = '$cluster' AND si.status IN ('running','starting','active')
      AND si.health_status = 'healthy' AND si.last_health_check > NOW() - INTERVAL '$stale seconds'"
}
gateway_discoverable() {
  local n
  n=$(healthy_gateways "$1")
  [ "${n:-0}" -ge 1 ] 2>/dev/null
}
session_token() { # session_token: the demo user's access JWT from /auth/login (cached per scenario)
  local cache="$STACK_STATE_DIR/session-$STACK_SCENARIO.jwt" jar exp
  # The runner outlives a scenario run (STACK_REUSE), so a cached token is reused only
  # while it has more than a minute left; access tokens live 15 minutes.
  if [ -s "$cache" ]; then
    exp=$(python3 -c 'import base64,json,sys; p=sys.argv[1].split(".")[1]; p+="="*(-len(p)%4); print(json.loads(base64.urlsafe_b64decode(p))["exp"])' "$(cat "$cache")" 2>/dev/null || echo 0)
    if [ "${exp:-0}" -gt $(($(date +%s) + 60)) ]; then cat "$cache"; return 0; fi
    rm -f "$cache"
  fi
  # A wallet tenant (the deployed-target run's test tenant, test-tenant.sh) has
  # no password: its session lives in the runner's cookie jar, and a jar a
  # sign-out ended is signed in again with the wallet.
  if [ -n "${STACK_SESSION_JAR:-}" ]; then
    if ! refresh_session_token "$STACK_SESSION_JAR" >"$cache" 2>/dev/null; then
      bash "$STACK_LIB_DIR/wallet-login.sh" jar "$STACK_SESSION_JAR" &&
        awk '$6 == "access_token" { print $7 }' "$STACK_SESSION_JAR" | tail -1 >"$cache"
    fi
    [ -s "$cache" ] || { rm -f "$cache"; echo "test tenant session sign-in failed" >&2; return 1; }
    cat "$cache"
    return 0
  fi
  jar=$(mktemp)
  curl -s -m 30 -c "$jar" -o /dev/null "$BRIDGE_URL/auth/login" -H 'Content-Type: application/json' \
    --data "$(jq -cn --arg e "$STACK_DEMO_EMAIL" --arg p "$STACK_DEMO_PASSWORD" --argjson b "$(bot_fields)" \
      '{email:$e, password:$p} + $b')"
  awk '$6 == "access_token" { print $7 }' "$jar" >"$cache"
  rm -f "$jar"
  [ -s "$cache" ] || { rm -f "$cache"; echo "demo session login failed" >&2; return 1; }
  cat "$cache"
}
refresh_session_token() { # refresh_session_token <cookie jar>: rotate the refresh cookie and return its access JWT
  local jar=$1 code token
  code=$(curl -s -m 30 -X POST -b "$jar" -c "$jar" -o /dev/null -w '%{http_code}' \
    "$BRIDGE_URL/auth/refresh") || { echo 'session refresh request failed' >&2; return 1; }
  [ "$code" = 200 ] || { echo "session refresh returned HTTP $code" >&2; return 1; }
  token=$(awk '$6 == "access_token" { print $7 }' "$jar" | tail -1)
  [ -n "$token" ] || { echo 'session refresh returned no access token' >&2; return 1; }
  printf '%s' "$token"
}
jar_session_token() { # jar_session_token <cookie jar>: the jar's access JWT, refreshed once it has a minute or less left
  local jar=$1 token exp
  token=$(awk '$6 == "access_token" { print $7 }' "$jar" 2>/dev/null | tail -1)
  # Access tokens live 15 minutes, which one long scenario step outlasts.
  exp=$(python3 -c 'import base64,json,sys; p=sys.argv[1].split(".")[1]; p+="="*(-len(p)%4); print(json.loads(base64.urlsafe_b64decode(p))["exp"])' "$token" 2>/dev/null || echo 0)
  if [ -n "$token" ] && [ "${exp:-0}" -gt $(($(date +%s) + 60)) ]; then
    printf '%s' "$token"
    return 0
  fi
  refresh_session_token "$jar"
}
gql_session() { # gql_session <query> [variables-json]: as the logged-in demo user
  local jwt
  jwt=$(session_token) || return 1
  gql "$1" "${2:-{\}}" "$jwt"
}
gql_ok() { # gql_ok <response> <jq path to typename> <wanted typename>
  echo "$1" | jq -e --arg t "$3" "(.errors == null) and ($2 == \$t)" >/dev/null 2>&1
}

create_stream() { # create_stream <name> <record:true|false> [liveVideoAbr] -> JSON {id streamId playbackId streamKey}
  local r
  r=$(gql 'mutation($i:CreateStreamInput!){createStream(input:$i){__typename ... on Stream{id streamId playbackId streamKey record dvrChapterMode} ... on ValidationError{message}}}' \
    "$(jq -cn --arg n "$1" --argjson r "$2" --arg abr "${3:-}" '{i:({name:$n,record:$r} + (if $abr=="" then {} else {liveVideoAbr:$abr} end))}')" | jq -c '.data.createStream // .')
  sweep_ledger created "$(echo "$r" | jq -r '.id // empty')" "$(echo "$r" | jq -r '.streamId // empty')"
  # Edge and Mist log lines name the stream by its internal name.
  [ -z "$(echo "$r" | jq -r '.streamId // empty')" ] ||
    ledger_own internal "$(internal_name_of "$(echo "$r" | jq -r '.streamId')" 2>/dev/null)"
  printf '%s\n' "$r"
}
# set_fixed_chapters <stream id> <seconds>: saves clock-aligned chapters of that
# length on the stream through the public API, so a recording's chapter length
# does not depend on the tenant's plan window. Applies from the next recording.
set_fixed_chapters() {
  local response
  response=$(gql 'mutation($id:ID!,$s:Int!){updateStream(id:$id,input:{dvrChapterMode:FIXED_INTERVAL,dvrChapterIntervalSeconds:$s}){__typename ... on Stream{dvrChapterMode dvrChapterIntervalSeconds} ... on ValidationError{message}}}' \
    "$(jq -cn --arg id "$1" --argjson s "$2" '{id:$id,s:$s}')") || return 1
  json_has "$response" ".errors==null and .data.updateStream.dvrChapterMode==\"FIXED_INTERVAL\" and .data.updateStream.dvrChapterIntervalSeconds==$2" ||
    { echo "    updateStream: $response"; return 1; }
}
# next_chapter_boundary <seconds> <epoch>: the first fixed-interval chapter
# boundary at or after the epoch; fixed chapters are aligned to Unix epoch 0.
next_chapter_boundary() { echo $((($2 + $1 - 1) / $1 * $1)); }
# media_timeline: reads the lines of `ffprobe -show_entries
# packet=pts_time[,duration_time] -of csv=p=0` on stdin and prints
# "<jumps> <span ms> <end ms>": the packets that start over one second after
# every earlier packet ended, from the first timestamp to the latest end, and
# that end. ffprobe ends a line with a comma for some inputs (TS over HLS), and
# prints N/A for a missing timestamp or duration; the fields are split on the
# comma and read as numbers so neither turns a comparison into a text one.
media_timeline() {
  sort -t, -k1,1g | awk -F, '$1 != "N/A" && $1 != "" {
      t = $1 + 0; d = ($2 == "N/A" || $2 == "") ? 0 : $2 + 0; e = t + d
      if (n++ == 0) { f = t; m = e } else { if (t > m + 1) j++; if (e > m) m = e }
    }
    END { printf "%d %d %d\n", j, (m - f) * 1000, m * 1000 + 0.5 }'
}
# sleep_until <epoch>: returns once the clock reaches the epoch.
sleep_until() {
  local left=$(($1 - $(date +%s)))
  [ "$left" -le 0 ] || sleep "$left"
}

# Scenarios delete their streams before the sweep runs, so the stream's API
# round-trip (scripts/stack/sweep.py, invariant "api") is captured here, just
# before the deletion.
# await_api: up to 60 s until the API lists streams again, so a cleanup that
# just started the control plane does not delete against one still starting.
await_api() {
  local _
  for _ in $(seq 1 30); do
    [ "$(gql '{streamsConnection(page:{first:1}){nodes{id}}}' '{}' | jq -r '.data.streamsConnection.nodes | type' 2>/dev/null)" = array ] && return 0
    sleep 2
  done
  return 1
}
delete_stream() {
  # A stream already deleted keeps the pre-deletion answer the ledger recorded;
  # a second deletion (e.g. an EXIT cleanup) would record "not found" over it.
  grep -qF "\"kind\":\"deleted\",\"id\":\"$1\"" "$STACK_STATE_DIR/sweep-ledger.jsonl" 2>/dev/null && return 0
  sweep_ledger deleted "$1" ''
  gql 'mutation($id:ID!){deleteStream(id:$id){__typename}}' "$(jq -cn --arg id "$1" '{id:$id}')" >/dev/null
}

# cleanup_run_objects [token]: deletes what scenario runs leave on a deployed
# target, after its sweep: every stream the run's ledger created, and every
# stream, VOD and clip of the tenant named as a scenario's ("stack-" streams,
# "stack " assets), which also recovers objects a killed earlier run left.
# Prints one line per deletion.
cleanup_run_objects() {
  local token=${1:-$STACK_API_TOKEN} ids id kind title r offset=0 page assets=''
  ids=$(jq -rs '[.[] | select(.kind == "deleted") | .id] as $gone
    | [.[] | select(.kind == "created" and .id != "" and (.id as $i | $gone | index($i) | not)) | .id] | unique[]' \
    "$STACK_STATE_DIR/sweep-ledger.jsonl" 2>/dev/null)
  r=$(gql '{streamsConnection(page:{first:500}){nodes{id name} pageInfo{hasNextPage}}}' '{}' "$token")
  ids=$(printf '%s\n%s\n' "$ids" "$(jq -r '.data.streamsConnection.nodes[]? | select(.name | startswith("stack-")) | .id' <<<"$r")" | sed '/^$/d' | sort -u)
  for id in $ids; do
    echo "cleanup: stream $id $(gql 'mutation($id:ID!){deleteStream(id:$id){__typename}}' "$(jq -cn --arg id "$id" '{id:$id}')" "$token" | jq -r '.data.deleteStream.__typename // .errors[0].message // "?"')"
  done
  # The whole listing is read before deleting so the offset pages do not shift.
  while :; do
    page=$(gql 'query($i:StorageArtifactsInput){storageArtifactsConnection(input:$i){nodes{kind hash title} hasNextPage}}' \
      "$(jq -cn --argjson o "$offset" '{i:{first:100, offset:$o}}')" "$token")
    # The deletes take the asset's relay id (VodAsset:/Clip:<hash>), not the storage artifact's id.
    assets+=$(jq -r '.data.storageArtifactsConnection.nodes[]? | select((.kind == "VOD" or .kind == "CLIP") and (.title | startswith("stack ")))
      | [.kind, ((if .kind == "VOD" then "VodAsset:" else "Clip:" end) + .hash | @base64), .title] | @tsv' <<<"$page")$'\n'
    [ "$(jq -r '.data.storageArtifactsConnection.hasNextPage // false' <<<"$page")" = true ] || break
    offset=$((offset + 100))
  done
  while IFS=$'\t' read -r kind id title; do
    [ -n "$id" ] || continue
    case "$kind" in
      VOD) echo "cleanup: vod $id ($title) $(gql 'mutation($id:ID!){deleteVodAsset(id:$id){__typename}}' "$(jq -cn --arg id "$id" '{id:$id}')" "$token" | jq -r '.data.deleteVodAsset.__typename // .errors[0].message // "?"')" ;;
      CLIP) echo "cleanup: clip $id ($title) $(gql 'mutation($id:ID!){deleteClip(id:$id){__typename}}' "$(jq -cn --arg id "$id" '{id:$id}')" "$token" | jq -r '.data.deleteClip.__typename // .errors[0].message // "?"')" ;;
    esac
  done <<<"$assets"
}

# ---- post-run sweep ---------------------------------------------------------

# sweep_ledger <created|deleted> <stream relay id> [stream uuid]: records a stream
# for the sweep; a deletion carries the stream's stream(id) and node(id)
# answers just before it.
sweep_ledger() {
  [ -n "$2" ] || return 0
  local stream='null' node='null'
  if [ "$1" = deleted ]; then
    stream=$(gql 'query($id:ID!){stream(id:$id){id streamId}}' "$(jq -cn --arg id "$2" '{id:$id}')")
    node=$(gql 'query($id:ID!){node(id:$id){id ... on Stream{streamId}}}' "$(jq -cn --arg id "$2" '{id:$id}')")
  fi
  jq -cn --arg k "$1" --arg id "$2" --arg u "${3:-}" --arg s "$STACK_SCENARIO" --argjson t "$(date +%s)" \
    --argjson st "${stream:-null}" --argjson nd "${node:-null}" \
    '{t:$t, scenario:$s, kind:$k, id:$id, stream_uuid:$u, stream:$st, node:$nd}' \
    >>"$STACK_STATE_DIR/sweep-ledger.jsonl" 2>/dev/null || true
}
# ledger_own <type> <id>: records an id the scenario created (a tenant, a
# node, a stream's internal name), so the sweep and the log check name this
# scenario for a finding that carries it while other scenarios run beside it
# (owners.py). Only a scenario's own calls are recorded.
ledger_own() {
  [ -n "$2" ] || return 0
  case "$STACK_SCENARIO" in [0-9]*-*) ;; *) return 0 ;; esac
  jq -cn --arg s "$STACK_SCENARIO" --arg ty "$1" --arg id "$2" --argjson t "$(date +%s)" \
    '{t:$t, scenario:$s, kind:"owned", type:$ty, id:$id}' >>"$STACK_STATE_DIR/sweep-ledger.jsonl" 2>/dev/null || true
}
# ledger_own_response <mutation response>: records the ids of what a creating
# mutation made (streams, playback ids, VOD, clip and recording hashes). Shared
# fixtures a scenario only changes, and the nodes it acts on, stay unowned.
ledger_own_response() {
  case "$STACK_SCENARIO" in [0-9]*-*) ;; *) return 0 ;; esac
  jq -c --arg s "$STACK_SCENARIO" --argjson t "$(date +%s)" --arg tenant "${STACK_TENANT_ID:-}" '
    [.. | objects | to_entries[]
      | select(.key | IN("streamId","playbackId","clipHash","artifactHash","dvrHash","hash","internalName"))
      | select((.value | type) == "string" and .value != "" and .value != $tenant)]
    | unique_by(.value)[] | {t:$t, scenario:$s, kind:"owned", type:.key, id:.value}' <<<"$1" \
    >>"$STACK_STATE_DIR/sweep-ledger.jsonl" 2>/dev/null || true
}
# sweep_allow <invariant> <entity> <detail regex> <reason>: a failure state this
# scenario produces on purpose. Narrow by design: one invariant (analytics, api,
# artifacts, dvr, host), one exact entity as the sweep names it (e.g.
# "vod <artifact hash>", "container edge"), and a regex the failure detail must
# match. Anything else about the entity still fails. Each entry carries the
# time it was written: the runner's state directory outlives a run
# (STACK_REUSE), and the sweep honours only entries written since its run began.
sweep_allow() {
  [ -n "$2" ] || return 0
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$STACK_SCENARIO" "$1" "$2" "$3" "$4" "$(date +%s)" >>"$STACK_STATE_DIR/sweep-allow.tsv"
}

# ---- databases --------------------------------------------------------------

pg() { # pg <db> <sql>: the service's own role, read-only use
  need psql || return 1
  PGPASSWORD="${POSTGRES_PASSWORD:-}" psql -h "$PG_HOST" -p "$PG_PORT" -U "$1" -d "$1" -v ON_ERROR_STOP=1 -Atc "$2" 2>/dev/null </dev/null
}
pg_diagnostic() { # pg_diagnostic <db> <sql>: retain SQL/client failures
  need psql || return 1
  PGPASSWORD="${POSTGRES_PASSWORD:-}" psql -h "$PG_HOST" -p "$PG_PORT" -U "$1" -d "$1" -v ON_ERROR_STOP=1 -Atc "$2" </dev/null
}
pg_fixture() { # pg_fixture <db> <sql>: isolated-stack fixture writes only
  [ "${STACK_TARGET:-stack}" != staging ] || { echo 'fixture SQL is forbidden on staging' >&2; return 1; }
  need psql || return 1
  PGPASSWORD="${POSTGRES_PASSWORD:-}" psql -h "$PG_HOST" -p "$PG_PORT" -U "$1" -d "$1" -v ON_ERROR_STOP=1 -Atc "$2" 2>/dev/null </dev/null
}
pg_fixture_diagnostic() {
  [ "${STACK_TARGET:-stack}" != staging ] || { echo 'fixture SQL is forbidden on staging' >&2; return 1; }
  pg_diagnostic "$@"
}

# A billing mutation also queues a durable entitlement reconciliation. Its
# acknowledgement follows the Quartermaster writes, so fixture restoration must
# wait for this owner phase before touching derived cluster-access rows.
billing_entitlement_reconciled() { # tenant
  local pending
  pending=$(pg_diagnostic purser "SELECT COUNT(*) FROM purser.media_authority_refresh_outbox
    WHERE tenant_id='$1' AND status <> 'completed'
      AND reason IN ('subscription_authority_changed','subscription_entitlement_changed',
                     'tier_entitlement_changed','billing_tier_authority_changed')") || {
    echo "failed to read billing entitlement reconciliation for tenant $1" >&2
    return 2
  }
  [[ "$pending" =~ ^[0-9]+$ ]] || {
    echo "invalid billing reconciliation count for tenant $1: $pending" >&2
    return 2
  }
  [ "$pending" = 0 ]
}
wait_billing_entitlement_reconcile() { # tenant [seconds]
  eventually "${2:-30}" "billing entitlement reconciliation completed for $1" billing_entitlement_reconciled "$1"
}

ch() { # ch <sql>: CLICKHOUSE_URL carries the credentials as query parameters
  curl -s -m 20 "$CLICKHOUSE_URL" --data-binary "$1"
}
# internal_name_of <stream uuid>: fails on anything but a UUID, such as
# createStream's Relay .id, and on a stream the tenant does not own, so an
# empty name never reaches a "no open session" check.
internal_name_of() {
  local name
  [[ $1 =~ ^[0-9a-fA-F]{8}-([0-9a-fA-F]{4}-){3}[0-9a-fA-F]{12}$ ]] ||
    { echo "internal_name_of: '$1' is not a stream UUID; pass createStream's streamId" >&2; return 1; }
  name=$(pg commodore "SELECT internal_name FROM commodore.streams WHERE tenant_id='$STACK_TENANT_ID' AND id='$1'") || return 1
  [ -n "$name" ] || { echo "internal_name_of: no stream $1 for tenant $STACK_TENANT_ID" >&2; return 1; }
  printf '%s\n' "$name"
}
# ingest_sessions <foghorn db> <internal name>: "id|node|ended_reason|started epoch|ended epoch"
# per ingest generation of the stream, oldest first. Mist runtimes are named
# live+<internal name>.
ingest_sessions() {
  pg "$1" "SELECT id, node_id, COALESCE(ended_reason,''), floor(EXTRACT(EPOCH FROM started_at))::bigint,
      COALESCE(floor(EXTRACT(EPOCH FROM ended_at))::bigint, 0)
    FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID'
      AND stream_internal_name IN ('$2', 'live+$2') ORDER BY started_at"
}
# open_generation <foghorn db> <internal name>: the open, projected session's id.
open_generation() {
  pg "$1" "SELECT id FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID'
      AND stream_internal_name IN ('$2', 'live+$2') AND ended_at IS NULL AND projection_state='active'
    ORDER BY started_at DESC"
}

# ---- media ------------------------------------------------------------------

# publish <rtmp base> <stream key> <WxH> <fps> <seconds> [metadata|webrtc|pausable]: background
# RTMP publisher. Prints the PID. A lavfi test pattern with a tone, 2 s GOP. By
# default it sends no FLV metadata; "metadata" sends onMetaData as OBS and most
# encoders do, which Mist ingests as a JSON track that carries no data.
# With PUBLISH_SOURCE=<file> it sends that file's streams unchanged instead,
# looped in real time for <seconds>; WxH and fps are then unused.
publish() {
  need ffmpeg || return 1
  local flvflags=no_metadata
  local video_opts=()
  [ "${6:-}" = metadata ] && flvflags=+add_keyframe_index
  [ "${6:-}" = webrtc ] && video_opts=(-profile:v baseline -bf 0)
  if [ "${6:-}" = pausable ]; then
    # rtmp_pause_publisher.py sends a rendered clip looped in real time after
    # onMetaData and an onTextData tag every second; SIGUSR1 stops its audio and
    # video while the data tags go on, SIGUSR2 resumes them.
    local clip="$STACK_STATE_DIR/pausable-$3-$4.flv"
    if [ ! -s "$clip" ]; then
      ffmpeg -hide_banner -loglevel error -y -f lavfi -i "testsrc2=size=$3:rate=$4" \
        -f lavfi -i 'sine=frequency=440:sample_rate=48000' -t 60 -c:v libx264 -preset veryfast -g $(($4 * 2)) \
        -pix_fmt yuv420p -c:a aac -b:a 96k -flvflags no_metadata -f flv "$clip.$$.tmp" || return 1
      mv "$clip.$$.tmp" "$clip" || return 1
    fi
    python3 "$STACK_LIB_DIR/rtmp_pause_publisher.py" "$1/$2" "$clip" "$5" >"$STACK_STATE_DIR/publish-$2.log" 2>&1 &
    echo $!
    return 0
  fi
  if [ -n "${PUBLISH_SOURCE:-}" ]; then
    ffmpeg -hide_banner -loglevel "${7:-error}" -re -stream_loop -1 -i "$PUBLISH_SOURCE" -t "$5" -c copy \
      -flvflags "$flvflags" -f flv "$1/$2" >"$STACK_STATE_DIR/publish-$2.log" 2>&1 &
    echo $!
    return 0
  fi
  ffmpeg -hide_banner -loglevel "${7:-error}" -re \
    -f lavfi -i "testsrc2=size=$3:rate=$4" -f lavfi -i 'sine=frequency=440:sample_rate=48000' \
    -t "$5" -c:v libx264 -preset veryfast -g $(($4 * 2)) "${video_opts[@]}" -pix_fmt yuv420p -c:a aac -b:a 96k \
    -flvflags "$flvflags" -f flv "$1/$2" >"$STACK_STATE_DIR/publish-$2.log" 2>&1 &
  echo $!
}
# publish runs ffmpeg inside the caller's $(...) subshell, so the PID it prints
# is not a child of the scenario shell and `wait` returns at once. Poll until the
# publisher is gone (bounded) instead.
wait_publisher() { # wait_publisher <pid> [timeout_seconds]
  local pid=$1 deadline=$(($(date +%s) + ${2:-600}))
  while kill -0 "$pid" 2>/dev/null; do
    [ "$(date +%s)" -lt "$deadline" ] || return 1
    sleep 1
  done
}
# stop_publisher <pid>: stops a publisher and waits until it is gone.
stop_publisher() {
  kill "$1" 2>/dev/null
  wait_publisher "$1" 10 || { kill -KILL "$1" 2>/dev/null; wait_publisher "$1" 10; }
}
# internal_name_of_key <stream key>: the internal name of the tenant's stream
# that the key publishes to.
internal_name_of_key() {
  pg commodore "SELECT internal_name FROM commodore.streams WHERE tenant_id='$STACK_TENANT_ID'
      AND stream_key='$1' AND deleted_at IS NULL"
}
# admitted_generation <foghorn db> <internal name> <since epoch>: the open,
# projected ingest session Foghorn admitted since then. A session from an
# earlier publisher of the same stream does not count.
admitted_generation() {
  pg "$1" "SELECT id FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID'
      AND stream_internal_name IN ('$2', 'live+$2') AND ended_at IS NULL AND projection_state='active'
      AND started_at >= to_timestamp($3) ORDER BY started_at DESC"
}

# publish_until_admitted <rtmp base> <stream key> <WxH> <fps> <seconds> [timeout] [metadata|webrtc]:
# scenario setup for a stream whose publisher must be live before a fault is
# injected. Restarts the publisher while its push is refused (a freshly started
# stack refuses ingest until placement authority is ready) and prints the PID
# of the one Foghorn admitted, read from the publishing edge's cell. A
# connected publisher is not proof: Mist holds it while it retries a slow
# PUSH_REWRITE and may still refuse it. Not for an admission under test.
publish_until_admitted() {
  local deadline=$(($(date +%s) + ${6:-120})) db=$FOGHORN_A_DB internal pid since earlier admitted
  [ "$1" = "$EDGE_B_RTMP" ] && db=$FOGHORN_B_DB
  internal=$(internal_name_of_key "$2")
  [ -n "$internal" ] || { echo "publish_until_admitted: no stream for the key" >&2; return 1; }
  while [ "$(date +%s)" -lt "$deadline" ]; do
    since=$(($(date +%s) - 2))
    # An earlier publisher's session can be within the two-second clock
    # allowance, or turn active only after this publish. Only a session that
    # did not exist yet, in any state, is this publish's admission.
    earlier=$(pg "$db" "SELECT id FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID'
        AND stream_internal_name IN ('$internal', 'live+$internal')") || return 1
    pid=$(publish "$1" "$2" "$3" "$4" "$5" "${7:-}") || return 1
    # Mist's PUSH_REWRITE retries end well inside this window; a publisher
    # still unadmitted at its end is stopped and restarted.
    for _ in $(seq 30); do
      kill -0 "$pid" 2>/dev/null || break
      admitted=$(admitted_generation "$db" "$internal" "$since") &&
        [ -n "$(grep -vxF -e "$earlier" <<<"$admitted" | grep .)" ] && { echo "$pid"; return 0; }
      sleep 1
    done
    # The next publisher or the caller must never overlap a refused one.
    stop_publisher "$pid" || return 1
    sleep 3
  done
  return 1
}
render_mp4() { # render_mp4 <out> <WxH> <fps> <seconds>
  need ffmpeg || return 1
  ffmpeg -hide_banner -loglevel error -y -f lavfi -i "testsrc2=size=$2:rate=$3" \
    -f lavfi -i 'sine=frequency=440:sample_rate=48000' -t "$4" -c:v libx264 -preset veryfast -g $(($3 * 2)) \
    -pix_fmt yuv420p -c:a aac -movflags +faststart "$1"
}

# location_at <foghorn> <playback id> [header...]: the viewer redirect, or empty.
location_at() {
  local base=$1 id=$2
  shift 2
  curl -s -m 10 -o /dev/null -D - "$@" "$base/play/$id/hls" | awk 'tolower($1)=="location:"{print $2}' | tr -d '\r'
}
play_status() { curl -s -m 10 -o /dev/null -w '%{http_code}' "$1/play/$2/hls"; }

# segment_fetch <master url>: "<code> <bytes>" for master -> variant -> first TS
# segment of one viewer session. Bytes count only aligned transport packets.
segment_fetch() {
  python3 - "$1" <<'PY' 2>/dev/null
import sys, urllib.request, urllib.parse
def get(url):
    with urllib.request.urlopen(url, timeout=10) as r:
        return r.status, r.read()
def entries(body, base):
    return [urllib.parse.urljoin(base, l.strip()) for l in body.decode("utf-8", "replace").splitlines()
            if l.strip() and not l.startswith("#")]
try:
    url = sys.argv[1]
    for _ in range(3):
        code, body = get(url)
        if url.split("?")[0].endswith(".m3u8"):
            nxt = entries(body, url)
            if not nxt:
                print(f"{code} 0"); sys.exit(0)
            url = nxt[0]
            continue
        valid = len(body) >= 3 * 188 and all(body[i] == 0x47 for i in (0, 188, 376))
        print(f"{code} {len(body) if valid else 0}"); sys.exit(0)
    print("000 0")
except Exception as exc:
    print(f"{getattr(exc, 'code', '000')} 0")
PY
}
media_at() { # media_at <foghorn> <playback id>: a resolved viewer gets real TS bytes
  local loc got
  loc=$(location_at "$1" "$2")
  [ -n "$loc" ] || return 1
  got=$(segment_fetch "$loc")
  case "$got" in 200\ *) [ "${got#200 }" -gt 0 ] ;; *) return 1 ;; esac
}
edge_a_location() { [[ "$1" == "${STACK_EDGE_A_LOCATION_PREFIX:-https://$EDGE_A_HOST/}"* ]]; }
# edge_node_domain <node id> <cluster id>: the node domain Foghorn seeds an
# edge with (pkg/dns EdgeNodeFQDN): edge-<node>.<cluster>.<root domain>.
edge_node_domain() {
  local label cluster
  label=$(printf '%s' "$1" | tr 'A-Z_' 'a-z-' | sed -E 's/[^a-z0-9-]/-/g; s/^-+//; s/-+$//')
  cluster=$(printf '%s' "$2" | tr 'A-Z_' 'a-z-' | sed -E 's/[^a-z0-9-]/-/g; s/^-+//; s/-+$//')
  case "$label" in edge-*) ;; *) label="edge-$label" ;; esac
  printf '%s.%s.%s\n' "$label" "$cluster" "${STACK_ROOT_DOMAIN:-frameworks.network}"
}
# start_private_edge <container> <node id> <cluster id> <enrollment token>
# <mist password>: a disposable edge bundle from the stack's edge image,
# enrolling into a tenant's cluster through cell A. Like the stack's own edges
# it serves HTTP through its Caddy on the node domain Foghorn seeds, which the
# container carries as a network alias, and trusts the stack CA.
start_private_edge() {
  local edge=$1 node=$2 cluster=$3 domain network image
  ledger_own node "$node"
  domain=$(edge_node_domain "$node" "$cluster")
  network=$(docker inspect -f '{{range $name,$config := .NetworkSettings.Networks}}{{$name}}{{end}}' "$(container_of edge)") || return 1
  image=$(docker inspect -f '{{.Image}}' "$(container_of edge)") || return 1
  docker create --name "$edge" --hostname "$node" --network "$network" --network-alias "$edge" --network-alias "$domain" \
    --shm-size 1g --memory 1536m --cpus 2 \
    -e EDGE_DOMAIN="$domain" -e NODE_ID="$node" -e EDGE_ENROLLMENT_TOKEN="$4" \
    -e FOGHORN_CONTROL_ADDR="${FOGHORN_A_CONTROL_ADDR:-foghorn.demo-media.frameworks.network:18029}" -e EDGE_PUBLIC_URL="https://$domain/view" \
    -e MIST_API_USERNAME=frameworks -e MIST_API_PASSWORD="$5" -e PORT=18007 -e LOG_LEVEL=info \
    -e GRPC_ALLOW_INSECURE=true \
    -e MISTSERVER_URL=http://localhost:4242 -e MISTSERVER_HTTP_URL=http://localhost:8080 \
    -e HELMSMAN_WEBHOOK_URL=http://localhost:18007 "$image" >/dev/null || return 1
  docker cp "$STACK_REPO/infrastructure/two-cell/mistserver-b.conf" "$edge:/etc/frameworks/mistserver.seed.conf" >/dev/null || return 1
  docker cp "$STACK_EDGE_TRUST_FILE" "$edge:/etc/ssl/certs/ca-certificates.crt" >/dev/null || return 1
  docker start "$edge" >/dev/null
}
# hls_position <master url>: the index of the newest segment of the first
# variant (media sequence + segment count), fetched from wherever the URL points
# (an edge address serves without Foghorn). Empty when unreachable.
hls_position() {
  python3 - "$1" <<'PY' 2>/dev/null
import sys, urllib.request, urllib.parse
def get(url):
    with urllib.request.urlopen(url, timeout=8) as r:
        return r.read().decode("utf-8", "replace")
url = sys.argv[1]
body = get(url)
if "#EXT-X-STREAM-INF" in body:
    url = urllib.parse.urljoin(url, next(l.strip() for l in body.splitlines() if l.strip() and not l.startswith("#")))
    body = get(url)
seq = next((int(l.split(":")[1]) for l in body.splitlines() if l.startswith("#EXT-X-MEDIA-SEQUENCE:")), 0)
print(seq + sum(1 for l in body.splitlines() if l.startswith("#EXTINF:")))
PY
}
# hls_session_url <master url>: the first variant's media playlist URL, which
# carries the viewer session Mist handed out, so polling it is one ongoing viewer.
hls_session_url() {
  python3 - "$1" <<'PY' 2>/dev/null
import sys, urllib.request, urllib.parse
with urllib.request.urlopen(sys.argv[1], timeout=8) as r:
    body = r.read().decode("utf-8", "replace")
print(urllib.parse.urljoin(sys.argv[1], next(l.strip() for l in body.splitlines() if l.strip() and not l.startswith("#"))))
PY
}
# hls_poll <media playlist url> [interval]: one ongoing viewer. Every interval
# (default 2 s) it fetches the playlist and its second-newest segment and
# prints "<unix time> ok|fail [why]" (a playlist alone is not media: Mist
# answers playlist requests of a refused session). Run it in the background
# (exec keeps $! the poller itself, so kill stops it).
hls_poll() {
  exec python3 -u - "$1" "${2:-2}" <<'PY' 2>/dev/null
import sys, time, urllib.request, urllib.parse
url, interval = sys.argv[1], float(sys.argv[2])
def get(u):
    with urllib.request.urlopen(u, timeout=8) as r:
        return r.read()
while True:
    why = ""
    try:
        body = get(url).decode("utf-8", "replace")
        segs = [l.strip() for l in body.splitlines() if l.strip() and not l.startswith("#")]
        if not segs:
            why = "empty-playlist"
        else:
            data = get(urllib.parse.urljoin(url, segs[-2] if len(segs) > 1 else segs[-1]))
            if len(data) < 3 * 188 or data[0] != 0x47:
                why = f"not-ts:{len(data)}"
    except Exception as e:
        why = f"{type(e).__name__}:{str(e)[:80]}".replace(" ", "_")
    print(f"{int(time.time())} {'fail ' + why if why else 'ok'}", flush=True)
    time.sleep(interval)
PY
}
# hls_poll_state <poll output file> <since unix time>: "ok" when every sample
# since then succeeded, "fail" when the latest one failed, empty with no sample.
hls_poll_state() {
  awk -v since="$2" '$1 >= since { n++; last = $2; if ($2 != "ok") bad++ } END { if (n) print (last == "fail" ? "fail" : (bad ? "mixed" : "ok")) }' "$1" 2>/dev/null
}
# Admitted viewers must keep receiving media during a sidecar restart, with a
# fresh successful TS read after it to rule out a stopped poller.
hls_restart_continuity_state() {
  awk -v since="$2" -v end="$4" -v now="$(date +%s)" '
    $1 >= since {
      n++; last=$2; at=$1
      if ($2 != "ok") bad++
      if ($2=="ok" && $1>end) recovered++
    }
    END {
      if (bad) print "fail"
      else if (!n || !recovered || now-at>10) print "pending"
      else print "ok"
    }' "$1" 2>/dev/null
}
master_variants() { # master_variants <master url>: "WxH bandwidth" per variant
  curl -s -m 10 "$1" | awk -F'RESOLUTION=' '/^#EXT-X-STREAM-INF/{split($2,a,","); print a[1]}'
}

# variant_spans <foghorn> <playback id>: "<resolution or -> <seconds>" per HLS
# variant of one viewer session, the seconds summed from its EXTINF entries.
variant_spans() {
  local loc
  loc=$(location_at "$1" "$2")
  if [ -z "$loc" ]; then
    echo "    no playback redirect from $1 (HTTP $(play_status "$1" "$2"))" >&2
    return 1
  fi
  python3 - "$loc" <<'PY'
import sys, urllib.request, urllib.parse
def get(url):
    try:
        with urllib.request.urlopen(url, timeout=15) as r:
            return r.read().decode("utf-8", "replace")
    except Exception as e:
        print(f"    {url}: {e}", file=sys.stderr)
        sys.exit(1)
master = sys.argv[1]
body = get(master)
res = "-"
variants = []
for line in body.splitlines():
    line = line.strip()
    if line.startswith("#EXT-X-STREAM-INF"):
        res = line.split("RESOLUTION=")[1].split(",")[0] if "RESOLUTION=" in line else "-"
    elif line and not line.startswith("#"):
        variants.append((res, urllib.parse.urljoin(master, line)))
        res = "-"
if not variants:
    variants = [("-", master)]
for res, url in variants:
    total = sum(float(l.split(":")[1].split(",")[0]) for l in get(url).splitlines() if l.startswith("#EXTINF:"))
    print(f"{res} {total:.1f}")
PY
}
# full_length <foghorn> <playback id> <seconds> [tolerance]: every variant of the
# asset spans the expected length (renditions included, so a ladder missing its
# first minute fails).
full_length() {
  local spans want=$3 tol=${4:-4}
  spans=$(variant_spans "$1" "$2") || return 1
  echo "    spans: $(echo "$spans" | tr '\n' ' ')"
  [ -n "$spans" ] && echo "$spans" | awk -v w="$want" -v t="$tol" '{ if ($2 < w - t || $2 > w + t) bad = 1 } END { exit bad }'
}

# every_replica <description> <playback id> <command-on-foghorn...>: runs the
# check once through every Foghorn replica of both cells; each must pass.
every_replica() {
  local what=$1 id=$2 base
  shift 2
  for base in $FOGHORN_A_URLS $FOGHORN_B_URLS; do
    if "$@" "$base" "$id"; then pass "$what via $base"; else fail "$what via $base"; fi
  done
}

# upload_vod <file> <title> [input-options-json]: multipart upload through presigned parts. A part that
# storage answers with a 5xx or not at all is sent again, as an uploading client does
# (--retry-all-errors: over HTTP/2 curl reports a 5xx as exit 56, which --retry alone does not repeat).
# Prints the completed VodAsset JSON. Presigned URLs are signed for their Host, so an
# address the runner cannot reach is redirected with STORAGE_CONNECT_TO
# ("host:port:target:port", curl --connect-to syntax) instead of being rewritten.
# UPLOAD_VOD_CREATED names a command that gets the artifact hash before any part is sent.
vod_part_size() { # vod_part_size: the part size of a createVodUpload response on stdin, as decimal digits
  # partSize is a GraphQL Float the gateway writes as %g (2.097152e+07); jq 1.7+ prints a
  # number literal as read, so floor makes it print as digits.
  jq -er '.data.createVodUpload.partSize | select(type == "number" and . > 0 and floor == .) | floor'
}
upload_vod() {
  local options='{}'
  [ "$#" -lt 3 ] || options=$3
  local file=$1 title=$2 size r upload part_size parts='[]' pn url etag connect=()
  size=$(stat -c %s "$file" 2>/dev/null || stat -f %z "$file")
  [ -n "${STORAGE_CONNECT_TO:-}" ] && connect=(--connect-to "$STORAGE_CONNECT_TO")
  r=$(gql 'mutation($i:CreateVodUploadInput!){createVodUpload(input:$i){__typename ... on VodUploadSession{id artifactHash playbackId partSize parts{partNumber presignedUrl}} ... on ValidationError{message}}}' \
    "$(jq -cn --argjson sz "$size" --arg f "$(basename "$file")" --arg t "$title" --argjson options "$options" '{i:({filename:$f,sizeBytes:$sz,contentType:"video/mp4",title:$t} + $options)}')")
  upload=$(echo "$r" | jq -r '.data.createVodUpload.id // empty')
  [ -n "$upload" ] || { echo "createVodUpload: $r" >&2; return 1; }
  [ -z "${UPLOAD_VOD_CREATED:-}" ] || "$UPLOAD_VOD_CREATED" "$(echo "$r" | jq -r '.data.createVodUpload.artifactHash')" >&2 || return 1
  part_size=$(echo "$r" | vod_part_size) || { echo 'createVodUpload returned no valid part size' >&2; return 1; }
  for pn in $(echo "$r" | jq -r '.data.createVodUpload.parts[].partNumber'); do
    url=$(echo "$r" | jq -r --argjson pn "$pn" '.data.createVodUpload.parts[]|select(.partNumber==$pn).presignedUrl')
    etag=$(python3 - "$file" "$part_size" "$pn" <<'PY' |
import os, sys
path, part_size, number = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
with open(path, 'rb') as source:
    offset = (number - 1) * part_size
    remaining = min(part_size, os.fstat(source.fileno()).st_size - offset)
    if offset < 0 or remaining <= 0:
        raise SystemExit('upload part is outside the source file')
    source.seek(offset)
    while remaining:
        chunk = source.read(min(1024 * 1024, remaining))
        if not chunk:
            raise SystemExit('source file ended while reading upload part')
        sys.stdout.buffer.write(chunk)
        remaining -= len(chunk)
PY
      curl -fsS -m 120 --retry "${UPLOAD_PART_RETRIES:-5}" --retry-all-errors ${connect[@]+"${connect[@]}"} -X PUT --data-binary @- -D - -o /dev/null "$url" | awk 'tolower($1)=="etag:"{etag=$2} END{print etag}' | tr -d '\r"') || { echo "part $pn upload failed" >&2; return 1; }
    [ -n "$etag" ] || { echo "part $pn upload returned no ETag" >&2; return 1; }
    parts=$(echo "$parts" | jq -c --argjson pn "$pn" --arg e "$etag" '. + [{partNumber:$pn,etag:$e}]')
  done
  gql 'mutation($i:CompleteVodUploadInput!){completeVodUpload(input:$i){__typename ... on VodAsset{id artifactHash playbackId status} ... on ValidationError{message}}}' \
    "$(jq -cn --arg u "$upload" --argjson p "$parts" '{i:{uploadId:$u,parts:$p}}')" | jq -c '.data.completeVodUpload // .'
}
vod_status() { gql 'query($id:ID!){node(id:$id){... on VodAsset{status errorMessage}}}' "$(jq -cn --arg id "$1" '{id:$id}')" | jq -r '.data.node.status // "?"'; }

# synced_with_index <foghorn db> <artifact hash>: rc 0 once the artifact is
# synced with its .dtsh index, 1 while not yet synced, 2 when it is synced
# without its index (one completion publishes both, so no reader may be handed
# the media while the index waits).
synced_with_index() {
  local row
  row=$(pg "$1" "SELECT COALESCE(sync_status,''), COALESCE(dtsh_synced,false) FROM foghorn.artifacts
    WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$2'")
  echo "    sync|dtsh_synced: ${row:-?}"
  case "$row" in
  "synced|t") return 0 ;;
  synced\|*) return 2 ;;
  esac
  return 1
}

# dtsh_generation_signals <since> <artifact hash> <service>: how often the
# service's relay answered a .dtsh read of the artifact with the 404 that makes
# Mist rebuild the index from the media.
dtsh_generation_signals() {
  log_json "$1" "select(.msg == \"relay returning dtsh generation signal\" and .asset_hash == \"$2\") | .reason" "$3" | wc -l | tr -d ' '
}

# processing_commit_lags <since> <artifact hash>: "<job id> <seconds>" for each
# processing job of the artifact an edge finished, from Helmsman's "Processing
# completed" to the first Foghorn replica's "Processing job completed" for the
# job, or "<job id> -" when no replica committed it. Both ends use the
# services' whole-second .time, which journald targets carry as well.
processing_commit_lags() {
  local since=$1 hash=$2 edges=("$STACK_EDGE_A_SERVICE") finished committed
  [ -n "${STACK_EDGE_B_SERVICE:-}" ] && edges+=("$STACK_EDGE_B_SERVICE")
  finished=$(log_json "$since" "select(.msg == \"Processing completed\" and .artifact_hash == \"$hash\") |
    {side: \"edge\", job: .job_id, at: .time}" "${edges[@]}") || return 1
  [ -n "$finished" ] || return 0
  committed=$(log_json "$since" 'select(.msg == "Processing job completed") | {side: "foghorn", job: .job_id, at: .time}' \
    "${FOGHORN_SERVICES[@]}") || return 1
  printf '%s\n%s\n' "$finished" "$committed" | processing_commit_lag_rows
}
# processing_commit_lag_rows: stdin the edge and Foghorn rows of
# processing_commit_lags; stdout its "<job id> <seconds|->" lines.
processing_commit_lag_rows() {
  jq -rs 'def epoch: sub("\\.[0-9]+"; "") | fromdateiso8601;
    (map(select(.side == "foghorn")) | group_by(.job) | map({key: .[0].job, value: (map(.at | epoch) | min)}) | from_entries) as $commit |
    map(select(.side == "edge"))[] | "\(.job) \(if $commit[.job] == null then "-" else $commit[.job] - (.at | epoch) end)"'
}
# processing_commits_within <seconds> <processing_commit_lags output>: at least
# one job, and Foghorn committed every one within <seconds> of the edge
# finishing it.
processing_commits_within() {
  local max=$1 rows=$2 job lag
  [ -n "$rows" ] || return 1
  while read -r job lag; do
    [ -n "$job" ] || continue
    [[ "$lag" =~ ^-?[0-9]+$ ]] && [ "$lag" -le "$max" ] || return 1
  done <<<"$rows"
}

# ---- tracks -----------------------------------------------------------------

# stream_origin_node <stream uuid>: the node of the stream's open ingest session,
# in either cell: the publisher's buffer.
stream_origin_node() {
  local internal db node
  internal=$(internal_name_of "$1")
  [ -n "$internal" ] || return 1
  for db in "$FOGHORN_A_DB" "$FOGHORN_B_DB"; do
    node=$(pg "$db" "SELECT node_id FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID'
      AND stream_internal_name IN ('$internal', 'live+$internal') AND ended_at IS NULL ORDER BY started_at DESC LIMIT 1")
    [ -n "$node" ] && { echo "$node"; return 0; }
  done
  return 1
}
# latest_tracks <stream uuid> [node]: "type codec WxH" lines from the newest track
# list of the node (default: the stream's origin, stream_origin_node). Every node
# holding the stream reports its own list under the same stream: a replica in
# another cell carries only what viewers see, so a ladder's masked source is in
# the origin's list alone. timestamp has second precision and Mist emits several
# lists within one second while tracks are added; the UUIDv7 event_id orders
# them within that second.
latest_tracks() {
  local node=${2:-}
  [ -n "$node" ] || node=$(stream_origin_node "$1") || return 1
  ch "SELECT track_list FROM periscope.track_list_events WHERE stream_id = toUUID('$1') AND node_id = '$node' ORDER BY timestamp DESC, toString(event_id) DESC LIMIT 1 FORMAT TSVRaw" |
    jq -r '(if type=="array" then .[] else (to_entries[]|.value) end) | "\(.track_type // .type // .trackType) \(.codec) \(.width // 0)x\(.height // 0)"' 2>/dev/null
}
video_heights() { # video_heights <stream uuid> [node]: sorted rendition heights, JPEG excluded
  latest_tracks "$1" "${2:-}" | awk '$1=="video" && $2!="JPEG" && $2!="PNG" {split($3,d,"x"); print d[2]}' | sort -n
}

# ---- webhooks ---------------------------------------------------------------

test_email() {
  local tag=$1 base=${STACK_TEST_EMAIL_BASE:-}
  if [ -z "$base" ]; then
    printf 'stack-%s@stack.test\n' "$tag"
  else
    printf '%s+%s@%s\n' "${base%@*}" "$tag" "${base#*@}"
  fi
}

# need_mailbox: BLOCKED unless sign-up mail can be read. The stack has Mailpit;
# a deployed target needs a mailbox of its own (STACK_MAIL_MODE=imap with
# STACK_TEST_EMAIL_BASE and STACK_MAIL_IMAP_HOST, _USER and _PASSWORD).
need_mailbox() {
  [ "${STACK_TARGET:-stack}" != staging ] || [ "$STACK_MAIL_MODE" = imap ] || {
    blocked 'no mailbox for sign-up mail: set STACK_MAIL_MODE=imap and its STACK_MAIL_IMAP_* settings in STACK_ENDPOINTS_FILE'
    return 1
  }
}
mail_seen() {
  local address=$1
  case "$STACK_MAIL_MODE" in
    imap) python3 "$STACK_LIB_DIR/imap-verification.py" exists "$address" ;;
    mailpit)
      curl -s -m 10 "$MAILPIT_API/api/v1/search?query=to:$address" |
        jq -e '.messages | length > 0' >/dev/null 2>&1
      ;;
    *) return 2 ;;
  esac
}

mail_token() {
  local address=$1 id
  case "$STACK_MAIL_MODE" in
    imap) python3 "$STACK_LIB_DIR/imap-verification.py" token "$address" ;;
    mailpit)
      id=$(curl -s -m 10 "$MAILPIT_API/api/v1/search?query=to:$address" | jq -r '.messages[0].ID // empty')
      [ -n "$id" ] || return 1
      curl -s -m 10 "$MAILPIT_API/api/v1/message/$id" | jq -r '.Text // ""' |
        grep -oE 'verify-email#token=[A-Za-z0-9%_.~-]+' | head -1 | sed 's/.*token=//' |
        python3 -c 'import sys,urllib.parse; print(urllib.parse.unquote(sys.stdin.read().strip()))'
      ;;
    *) return 2 ;;
  esac
}

# state_lock <name>: holds the state directory's lock <name> until
# state_unlock <name>, waiting up to 120 s. Scenarios of one tenant that run
# side by side share its state directory. A lock whose holder died is taken
# over; mkdir is the lock because a deployed-target run executes scenarios on
# a host that may lack flock.
state_lock() {
  local dir="$STACK_STATE_DIR/locks/$1.lock" deadline=$(($(date +%s) + 120)) holder
  mkdir -p "$STACK_STATE_DIR/locks"
  until mkdir "$dir" 2>/dev/null; do
    holder=$(cat "$dir/pid" 2>/dev/null)
    if [ -n "$holder" ] && ! kill -0 "$holder" 2>/dev/null; then
      rm -rf "$dir"
      continue
    fi
    [ "$(date +%s)" -lt "$deadline" ] || { echo "state_lock $1: still held by ${holder:-?}" >&2; return 1; }
    sleep 0.2
  done
  echo "${BASHPID:-$$}" >"$dir/pid"
}
state_unlock() { rm -rf "$STACK_STATE_DIR/locks/$1.lock"; }

# webhook_endpoint: one "*" endpoint at the receiver per tenant state
# directory and run; prints "<endpoint id> <whsec secret> <url>". Each endpoint
# has its own path under the receiver, so a scenario reads only its tenant's
# deliveries while other tenants' scenarios run beside it. Created under a
# lock: two scenarios creating it at once would each keep a different secret,
# and every delivery signed with the other one would read INVALID.
webhook_endpoint() {
  local cache="$STACK_STATE_DIR/webhook-endpoint" r rc=0 url
  if [ -s "$cache" ]; then cat "$cache"; return 0; fi
  state_lock webhook-endpoint || return 1
  if [ ! -s "$cache" ]; then
    url="$RECEIVER_HOOK_URL/$(python3 -c 'import secrets; print(secrets.token_hex(8))')"
    r=$(gql_session 'mutation($i:CreateWebhookEndpointInput!){createWebhookEndpoint(input:$i){__typename ... on WebhookEndpointSecret{secret endpoint{id}} ... on ValidationError{message}}}' \
      "$(jq -cn --arg u "$url" '{i:{url:$u,description:"stack scenarios",eventTypes:["*"]}}')")
    echo "$r" | jq -r --arg u "$url" '.data.createWebhookEndpoint | select(.__typename=="WebhookEndpointSecret") | "\(.endpoint.id) \(.secret) \($u)"' >"$cache.new"
    if [ -s "$cache.new" ]; then
      mv "$cache.new" "$cache"
    else
      echo "createWebhookEndpoint: $r" >&2
      rm -f "$cache.new"
      rc=1
    fi
  fi
  state_unlock webhook-endpoint
  [ "$rc" = 0 ] && cat "$cache"
}
webhook_requests() { curl -s -m 10 "$RECEIVER_URL/requests"; }

# webhook_events <since-epoch>: "<type> <webhook-id> <sig-valid> <data-json>" per
# delivery to this state directory's endpoint received at or after since,
# signatures checked against the endpoint secret. An endpoint cached without
# its URL (created before endpoints had their own path) reads the receiver's
# shared path.
webhook_events() {
  local endpoint secret url
  endpoint=$(webhook_endpoint)
  secret=$(awk '{print $2}' <<<"$endpoint")
  url=$(awk '{print $3}' <<<"$endpoint")
  webhook_requests | python3 -c '
import base64, hashlib, hmac, json, sys, urllib.parse
since, secret, url = float(sys.argv[1]), sys.argv[2], sys.argv[3]
path = urllib.parse.urlsplit(url).path
key = base64.b64decode(secret.split("_", 1)[1]) if "_" in secret else b""
raw = sys.stdin.read().strip()
rows = json.loads(raw) if raw.startswith("[") else [json.loads(l) for l in raw.splitlines() if l.strip()]
for r in rows:
    if float(r.get("t", 0)) < since:
        continue
    if urllib.parse.urlsplit(r.get("path") or "").path != path:
        continue
    h = {k.lower(): v for k, v in (r.get("headers") or {}).items()}
    mid, stamp, sigs = h.get("webhook-id", ""), h.get("webhook-timestamp", ""), h.get("webhook-signature", "")
    body = r.get("body", "")
    want = base64.b64encode(hmac.new(key, f"{mid}.{stamp}.{body}".encode(), hashlib.sha256).digest()).decode()
    ok = any(hmac.compare_digest(want, s.split(",", 1)[1]) for s in sigs.split() if s.startswith("v1,"))
    try:
        b = json.loads(body)
    except Exception:
        b = {}
    print(b.get("type", "?"), mid, "valid" if ok else "INVALID", json.dumps(b.get("data") or {}, separators=(",", ":")))
' "$1" "$secret" "${url:-$RECEIVER_HOOK_URL}"
}
# saw_event <since> <type> [jq filter on data]: at least one signed delivery.
saw_event() {
  webhook_events "$1" | awk -v t="$2" '$1==t && $3=="valid"{ $1=$2=$3=""; print substr($0,4) }' |
    while read -r data; do echo "$data" | jq -e "${3:-true}" >/dev/null 2>&1 && { echo hit; break; }; done | grep -q hit
}

# publish_refused checks durable admission history, including sessions which
# ended before the observation. Publisher exit alone never proves refusal.
publish_refused() {
  local db=$1 internal=$2 rtmp=$3 key=$4 before after probe open
  before=$(pg "$db" "SELECT COUNT(*) FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID' AND stream_internal_name IN ('$internal','live+$internal')") || return 1
  probe=$(publish "$rtmp" "$key" 320x240 10 60 "" debug) || return 1
  for _ in $(seq 35); do
    sleep 1
    after=$(pg "$db" "SELECT COUNT(*) FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID' AND stream_internal_name IN ('$internal','live+$internal')") || { stop_publisher "$probe"; return 1; }
    if [ "$after" != "$before" ]; then
      # Admitted: the next publish must meet neither this one nor its session.
      stop_publisher "$probe"
      for _ in $(seq 60); do
        open=$(open_generation "$db" "$internal") && [ -z "$open" ] && return 1
        sleep 1
      done
      echo "publish_refused: the admitted probe's session is still open" >&2
      return 1
    fi
  done
  stop_publisher "$probe" || return 1
  # createStream succeeded before ffmpeg sends publish: an unreachable edge
  # cannot satisfy this positive control for the refused attempt.
  # Native RTMP and librtmp use different outbound-command debug lines.
  # FCPublish and server status responses alone do not prove publish was sent.
  grep -Eq 'Sending publish command|^Invoking publish[[:space:]]*$' "$STACK_STATE_DIR/publish-$key.log"
}

if [ -n "${STACK_ADAPTER_FILE:-}" ]; then
  # shellcheck source=/dev/null
  . "$STACK_ADAPTER_FILE"
fi
