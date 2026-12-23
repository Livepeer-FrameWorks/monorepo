#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, black-holes single replicas; on staging a host carries several services at once and Commodore has no second replica
# concurrency: exclusive
# services: bridge cli commodore edge foghorn periscope quartermaster
# A null-routed host keeps its processes running and answers nothing: no FIN or
# RST reaches a peer, so every connection to it goes silent instead of failing.
# One replica of every replicated service is cut off that way at once, with
# iptables DROP in its network namespace (lib.sh netfault_blackhole). Where a
# service elects work, the replica cut off is the one holding it: the session
# advisory lock holder of Quartermaster, Commodore and Periscope ingest, and the
# PeerManager lease holder of each Foghorn cell. Within bounded times:
#   - Postgres ends every session of the cut-off replicas, and with them every
#     session lock they held (server keepalive, about 30 s);
#   - each cell's PeerManager lease names a surviving replica;
#   - the API, stream creation, a new publish, the viewers of both cells and
#     cross-cell resolves work through the survivors, and the surviving
#     Periscope ingest replica takes over the analytics partitions;
#   - Quartermaster's elected health poller marks every cut-off instance
#     unhealthy, the signal behind the ServiceDown alert.
# With the blackhole lifted every replica serves, reconnects to Postgres and is
# healthy again.
# Catches: the regional-eu-1 null route (a vanished Periscope replica's dead
# database session held the ledger rebuild lease for over 70 minutes), gRPC
# clients without keepalive that keep sending RPCs into a silent replica's
# connection until TCP gives up, a ClickHouse or federation connection that
# waits out a silent peer for minutes.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl psql docker || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'black-holing hosts needs an isolated stack'; finish; }

SESSION_BOUND=${STACK_SILENT_SESSION_SECONDS:-60}
LEASE_BOUND=${STACK_SILENT_LEASE_SECONDS:-30}
SERVE_BOUND=${STACK_SILENT_SERVE_SECONDS:-90}
STEADY_SECONDS=${STACK_SILENT_STEADY_SECONDS:-60}
PUBLISH_BOUND=${STACK_SILENT_PUBLISH_SECONDS:-150}
ANALYTICS_BOUND=${STACK_SILENT_ANALYTICS_SECONDS:-180}
HEALTH_BOUND=${STACK_SILENT_HEALTH_SECONDS:-150}
RECOVER_BOUND=${STACK_SILENT_RECOVER_SECONDS:-180}

for svc in quartermaster-2 commodore-2 bridge-2 foghorn-2 foghorn-b-2 periscope-ingest-2; do
  stack_service_exists "$svc" || { blocked "$svc is not running; the stack lacks a second replica to fail over to"; finish; }
done

# advisory_holder <db> <service> <other>: whichever of the two replicas holds a
# session advisory lock in the database now; the first when neither does.
advisory_holder() {
  local db=$1 first=$2 second=$3 holders
  holders=$(pg "$db" "SELECT DISTINCT host(a.client_addr) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
    WHERE l.locktype = 'advisory' AND l.granted AND a.datname = current_database() AND a.client_addr IS NOT NULL")
  if [ -n "$holders" ] && grep -qxF "$(stack_ipv4 "$second")" <<<"$holders"; then
    echo "$second"
  else
    echo "$first"
  fi
}
# foghorn_cluster <foghorn service>: the CLUSTER_ID the replica runs with. It
# scopes the cell's Redis keys and names the cell's control plane
# (central-primary), not the media cluster its edges join (demo-media).
foghorn_cluster() {
  docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$(container_of "$1")" 2>/dev/null | sed -n 's/^CLUSTER_ID=//p'
}
# peer_leader <redis service> <foghorn service>: the instance holding the
# PeerManager lease of the Foghorn replica's cell.
peer_leader() {
  local cluster
  cluster=$(foghorn_cluster "$2")
  [ -n "$cluster" ] || return 1
  stack_exec "$1" valkey-cli --raw get "{$cluster}:leader:peer_manager" 2>/dev/null | tr -d '\r'
}
foghorn_service_of() { # foghorn_service_of <FOGHORN_INSTANCE_ID>
  case "$1" in
    foghorn-1) echo foghorn ;;
    foghorn-2 | foghorn-b | foghorn-b-2) echo "$1" ;;
    *) return 1 ;;
  esac
}
base_of() { # base_of <foghorn service>: its /play base URL
  local b
  for b in $FOGHORN_A_URLS $FOGHORN_B_URLS; do
    case "$b" in "http://$1:"*) echo "$b"; return ;; esac
  done
}

FOGHORN_A_CUT=$(foghorn_service_of "$(peer_leader foghorn-redis foghorn)") ||
  { fail "cell A's PeerManager lease names no Foghorn replica"; finish; }
FOGHORN_B_CUT=$(foghorn_service_of "$(peer_leader foghorn-redis-b foghorn-b)") ||
  { fail "cell B's PeerManager lease names no Foghorn replica"; finish; }
QM_CUT=$(advisory_holder quartermaster quartermaster quartermaster-2)
COMMODORE_CUT=$(advisory_holder commodore commodore commodore-2)
PERISCOPE_CUT=$(advisory_holder periscope periscope-ingest periscope-ingest-2)
CUT=("$QM_CUT" "$COMMODORE_CUT" bridge-2 "$PERISCOPE_CUT" "$FOGHORN_A_CUT" "$FOGHORN_B_CUT")
# db_of <service>: the database the service's sessions use, empty for none.
db_of() {
  case "$1" in
    quartermaster*) echo quartermaster ;;
    commodore*) echo commodore ;;
    periscope-ingest*) echo periscope ;;
    foghorn-b*) echo "$FOGHORN_B_DB" ;;
    foghorn*) echo "$FOGHORN_A_DB" ;;
  esac
}
declare -A IP
for svc in "${CUT[@]}"; do
  IP[$svc]=$(stack_ipv4 "$svc")
  [ -n "${IP[$svc]}" ] || { blocked "no stack address for $svc"; finish; }
done
SURVIVING_BASES=()
for b in $FOGHORN_A_URLS $FOGHORN_B_URLS; do
  [ "$b" = "$(base_of "$FOGHORN_A_CUT")" ] || [ "$b" = "$(base_of "$FOGHORN_B_CUT")" ] || SURVIVING_BASES+=("$b")
done
log "cut off: ${CUT[*]}; Foghorn survivors: ${SURVIVING_BASES[*]}"

SA=$(create_stream "stack-silent-a-$(date +%s)" false)
SB=$(create_stream "stack-silent-b-$(date +%s)" false)
SIDA=$(echo "$SA" | jq -r '.id // empty')
SIDB=$(echo "$SB" | jq -r '.id // empty')
[ -n "$SIDA" ] && [ -n "$SIDB" ] || { fail "createStream: $SA $SB"; finish; }
PBA=$(echo "$SA" | jq -r '.playbackId')
PBB=$(echo "$SB" | jq -r '.playbackId')
LIFETIME=$((SERVE_BOUND + STEADY_SECONDS + PUBLISH_BOUND + ANALYTICS_BOUND + HEALTH_BOUND + RECOVER_BOUND + 600))
PUBA=$(publish_until_admitted "$EDGE_A_RTMP" "$(echo "$SA" | jq -r '.streamKey')" 640x360 15 "$LIFETIME") ||
  { fail "cell A publisher never admitted"; finish; }
PUBB=$(publish_until_admitted "$EDGE_B_RTMP" "$(echo "$SB" | jq -r '.streamKey')" 640x360 15 "$LIFETIME") ||
  { kill "$PUBA"; fail "cell B publisher never admitted"; finish; }
PUBC="" SIDC="" CUT_ACTIVE=0
lift() {
  local svc
  for svc in "${CUT[@]}"; do netfault_stop "$svc"; done
  CUT_ACTIVE=0
}
trap 'kill $PUBA $PUBB $PUBC 2>/dev/null; [ "$CUT_ACTIVE" = 1 ] && lift; delete_stream "$SIDA"; delete_stream "$SIDB"; [ -n "$SIDC" ] && delete_stream "$SIDC"' EXIT
for base in "${SURVIVING_BASES[@]}"; do
  eventually 120 "before the cut, cell A stream plays via $base" media_at "$base" "$PBA"
  eventually 120 "before the cut, cell B stream plays via $base" media_at "$base" "$PBB"
done

for svc in "${CUT[@]}"; do netfault_start "$svc" || finish; done
log "black-hole ${CUT[*]}"
CUT_ACTIVE=1
for svc in "${CUT[@]}"; do
  netfault_blackhole "$svc" || { fail "black-hole $svc"; finish; }
done

# ---- while cut off ------------------------------------------------------------

no_sessions_from() { # no_sessions_from <service>: Postgres holds no session of it
  local db count
  db=$(db_of "$1")
  count=$(pg "$db" "SELECT count(*) FROM pg_stat_activity WHERE host(client_addr) = '${IP[$1]}'") || return 1
  [ "$count" = 0 ]
}
for svc in "${CUT[@]}"; do
  [ -n "$(db_of "$svc")" ] || continue
  eventually "$SESSION_BOUND" "Postgres ends every session, and session lock, of the silent $svc" no_sessions_from "$svc"
done

lease_on_survivor() { # lease_on_survivor <redis> <foghorn service of the cell> <cut foghorn service>
  local holder
  holder=$(foghorn_service_of "$(peer_leader "$1" "$2")") || return 1
  [ "$holder" != "$3" ]
}
eventually "$LEASE_BOUND" "cell A's PeerManager lease moves off the silent $FOGHORN_A_CUT" lease_on_survivor foghorn-redis foghorn "$FOGHORN_A_CUT"
eventually "$LEASE_BOUND" "cell B's PeerManager lease moves off the silent $FOGHORN_B_CUT" lease_on_survivor foghorn-redis-b foghorn-b "$FOGHORN_B_CUT"

streams_listed() { json_has "$(gql '{streamsConnection(page:{first:1}){totalCount}}')" '.data.streamsConnection.totalCount >= 0'; }
nodes_listed() { json_has "$(gql_session '{nodesConnection(page:{first:5}){nodes{nodeName}}}')" '(.errors == null) and (.data.nodesConnection.nodes | length) >= 1'; }
eventually "$SERVE_BOUND" "GraphQL reads streams through the surviving Commodore" streams_listed
eventually "$SERVE_BOUND" "GraphQL reads nodes through the surviving Quartermaster" nodes_listed

both_resolve() { # both_resolve: both streams resolve through every surviving Foghorn
  local base pb code
  for base in "${SURVIVING_BASES[@]}"; do
    for pb in "$PBA" "$PBB"; do
      code=$(play_status "$base" "$pb")
      case "$code" in 307 | 302) ;; *) return 1 ;; esac
    done
  done
}
eventually "$SERVE_BOUND" "both cells' streams resolve through every surviving Foghorn" both_resolve
# Once failed over, the survivors keep resolving on every attempt: nothing
# may still wait on a silent peer's connection.
steady_bad=0 steady_total=0
steady_end=$(($(date +%s) + STEADY_SECONDS))
while [ "$(date +%s)" -lt "$steady_end" ]; do
  steady_total=$((steady_total + 1))
  both_resolve || steady_bad=$((steady_bad + 1))
  sleep 1
done
check "for ${STEADY_SECONDS}s after failover, $steady_bad of $steady_total resolve rounds through the survivors failed" [ "$steady_bad" = 0 ]
for base in "${SURVIVING_BASES[@]}"; do
  eventually "$SERVE_BOUND" "a viewer of cell A's stream gets media via $base" media_at "$base" "$PBA"
  eventually "$SERVE_BOUND" "a viewer of cell B's stream gets media via $base" media_at "$base" "$PBB"
done

SC=$(create_stream "stack-silent-c-$(date +%s)" false)
SIDC=$(echo "$SC" | jq -r '.id // empty')
if [ -n "$SIDC" ]; then
  pass "createStream with one replica of every service silent"
  PBC=$(echo "$SC" | jq -r '.playbackId')
  UUIDC=$(echo "$SC" | jq -r '.streamId')
  PUBC=$(publish "$EDGE_A_RTMP" "$(echo "$SC" | jq -r '.streamKey')" 640x360 15 "$LIFETIME")
  eventually "$PUBLISH_BOUND" "a new publish is admitted and served through the survivors" media_at "${SURVIVING_BASES[0]}" "$PBC"
  started_in_analytics() {
    [ "$(ch "SELECT count() FROM periscope.stream_event_log WHERE tenant_id = toUUID('$STACK_TENANT_ID')
      AND stream_id = toUUID('$UUIDC') AND event_type = 'stream_start'")" -ge 1 ] 2>/dev/null
  }
  eventually "$ANALYTICS_BOUND" "the surviving Periscope ingest replica records the new stream's start" started_in_analytics
else
  fail "createStream with one replica of every service silent: $SC"
fi

instance_health() { # instance_health <service>: "<instances> <healthy instances>" of its running rows
  pg quartermaster "SELECT count(*) || ' ' || count(*) FILTER (WHERE health_status = 'healthy')
    FROM quartermaster.service_instances WHERE advertise_host = '$(advertise_host_of "$1")' AND status = 'running'"
}
marked_unhealthy() {
  local total healthy
  read -r total healthy <<<"$(instance_health "$1")"
  [ "${total:-0}" -ge 1 ] && [ "$healthy" = 0 ]
}
for svc in "${CUT[@]}"; do
  eventually "$HEALTH_BOUND" "Quartermaster's elected poller marks the silent $svc unhealthy" marked_unhealthy "$svc"
done

# ---- lifted -------------------------------------------------------------------

log "lift the blackhole"
lift
marked_healthy() {
  local total healthy
  read -r total healthy <<<"$(instance_health "$1")"
  [ "${total:-0}" -ge 1 ] && [ "$healthy" = "$total" ]
}
sessions_back() { # sessions_back <service>: it holds Postgres sessions again
  local count
  count=$(pg "$(db_of "$1")" "SELECT count(*) FROM pg_stat_activity WHERE host(client_addr) = '${IP[$1]}'") || return 1
  [ "${count:-0}" -ge 1 ]
}
for svc in "${CUT[@]}"; do
  eventually "$RECOVER_BOUND" "$svc is healthy again" stack_healthy "$svc"
  eventually "$RECOVER_BOUND" "Quartermaster marks $svc healthy again" marked_healthy "$svc"
  [ -z "$(db_of "$svc")" ] || eventually "$RECOVER_BOUND" "$svc reconnects to Postgres" sessions_back "$svc"
done
for svc in "$FOGHORN_A_CUT" "$FOGHORN_B_CUT"; do
  base=$(base_of "$svc")
  eventually "$RECOVER_BOUND" "$svc resolves cell A's stream again" media_at "$base" "$PBA"
  eventually "$RECOVER_BOUND" "$svc resolves cell B's stream again" media_at "$base" "$PBB"
done
check "GraphQL reads streams after the blackhole lifted" streams_listed
finish
