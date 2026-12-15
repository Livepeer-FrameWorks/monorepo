#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, cuts the Quartermaster replica that runs the health poller off from everything but Postgres
# concurrency: exclusive
# services: bridge commodore foghorn quartermaster
# A half-partitioned Quartermaster replica reaches Postgres and nothing else
# (lib.sh netfault_partition), so it keeps its session lock and with it the
# health poller election, while every probe it sends fails. Recording those
# probes would mark every other instance unhealthy and take them out of
# Navigator DNS everywhere. The poller holds such a round's verdicts and stands
# down (api_tenants/internal/handlers/poller.go holdUnhealthyVerdicts). Within
# bounded times:
#   - every instance other than the cut replica's own stays healthy in
#     Quartermaster, and the healthy members Quartermaster gives Navigator for
#     the DNS-managed services stay the same, for the whole partition;
#   - the surviving replica takes the poller election within about two
#     rounds, as the store every replica reads records it;
#   - with the partition lifted, the cut replica's
#     quartermaster_health_poller_suppressed_rounds_total has risen.
# Catches: a poller cut off from the network that turns its own isolation into
# unhealthy verdicts for every other host.
. "$(dirname "$0")/../lib.sh"

need jq curl psql docker || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'partitioning hosts needs an isolated stack'; finish; }

# The stack polls every 30 s, varied by up to 25 percent.
ROUND_SECONDS=${STACK_QM_PARTITION_ROUND_SECONDS:-38}
LEASE_BOUND=${STACK_QM_PARTITION_LEASE_SECONDS:-$((ROUND_SECONDS * 3))}
TAKEOVER_BOUND=${STACK_QM_PARTITION_TAKEOVER_SECONDS:-$((ROUND_SECONDS * 2 + 30))}
STEADY_SECONDS=${STACK_QM_PARTITION_STEADY_SECONDS:-$((ROUND_SECONDS * 2))}
RECOVER_BOUND=${STACK_QM_PARTITION_RECOVER_SECONDS:-180}
POLLER_JOB=quartermaster-health-poller
REPLICAS=(quartermaster quartermaster-2)
DNS_TYPES=(bridge foghorn)

for svc in "${REPLICAS[@]}"; do
  stack_service_exists "$svc" || { blocked "$svc is not running; the stack lacks a second Quartermaster replica"; finish; }
done

# replica_id <service>: the identity the replica records as a lease holder, its host name.
replica_id() { docker inspect -f '{{.Config.Hostname}}' "$(container_of "$1")" 2>/dev/null; }
metrics_of() { curl -fsS -m 5 "http://$1:18002/metrics" 2>/dev/null; }
# counter_value <metric>: the unlabelled counter's value in the metrics on stdin, in whole units; 0 when absent.
counter_value() {
  awk -v m="$1" '$1 == m { v = $2 } END { printf "%d\n", v + 0 }'
}
# poller_record: "<holder> <heartbeat unix seconds>" of the poller election in the store.
poller_record() {
  pg quartermaster "SELECT holder || ' ' || floor(extract(epoch FROM heartbeat_at))::bigint
    FROM quartermaster.elected_jobs WHERE job_name = '$POLLER_JOB'"
}
# healthy_instances <excluded service>: "<host> <service id>" of every running
# instance stored healthy, other than the excluded service's own.
healthy_instances() {
  pg quartermaster "SELECT advertise_host || ' ' || service_id FROM quartermaster.service_instances
    WHERE status = 'running' AND health_status = 'healthy' AND advertise_host <> '$(advertise_host_of "$1")' ORDER BY 1"
}
# dns_healthy_count: the healthy member count in a ListHealthyNodesForDNS answer on stdin.
dns_healthy_count() { jq -r '.healthyNodes // 0' 2>/dev/null; }
# dns_members <service> <type>: Quartermaster's healthy DNS members of the type, asked of the given replica.
dns_members() {
  printf '{"serviceType":"%s"}' "$2" | stack_exec commodore sh -c \
    'grpcurl -cacert "$GRPC_TLS_CA_PATH" -servername "${QUARTERMASTER_GRPC_ADDR%:*}" -max-time 10 \
      -H "authorization: Bearer $SERVICE_TOKEN" -d @ "$1:${QUARTERMASTER_GRPC_ADDR##*:}" quartermaster.NodeService/ListHealthyNodesForDNS' sh "$1" |
    dns_healthy_count
}

holder_known() {
  local holder
  read -r holder _ <<<"$(poller_record)"
  [ -n "$holder" ] && { [ "$holder" = "$(replica_id quartermaster)" ] || [ "$holder" = "$(replica_id quartermaster-2)" ]; }
}
eventually "$LEASE_BOUND" "the store records a Quartermaster replica as the health poller's holder" holder_known || finish
read -r HOLDER _ <<<"$(poller_record)"
CUT=quartermaster SURVIVOR=quartermaster-2
[ "$HOLDER" = "$(replica_id quartermaster-2)" ] && CUT=quartermaster-2 SURVIVOR=quartermaster
CUT_ID=$HOLDER
SURVIVOR_ID=$(replica_id "$SURVIVOR")
PG_IP=$(stack_ipv4 postgres)
[ -n "$PG_IP" ] && [ -n "$SURVIVOR_ID" ] || { blocked "no Postgres address or $SURVIVOR identity"; finish; }
log "the health poller runs on $CUT ($CUT_ID)"

SUPPRESSED_BEFORE=$(metrics_of "$CUT" | counter_value quartermaster_health_poller_suppressed_rounds_total)
HEALTHY_BEFORE=$(healthy_instances "$CUT")
[ -n "$HEALTHY_BEFORE" ] || { blocked "no healthy instances to watch"; finish; }
declare -A DNS_BEFORE
for type in "${DNS_TYPES[@]}"; do
  DNS_BEFORE[$type]=$(dns_members "$SURVIVOR" "$type")
  [ "${DNS_BEFORE[$type]:-0}" -ge 1 ] || { blocked "Quartermaster gives Navigator no healthy $type member"; finish; }
done

netfault_start "$CUT" || finish
PARTITIONED=1
trap '[ "$PARTITIONED" = 1 ] && netfault_stop "$CUT"' EXIT
log "half-partition $CUT: it keeps postgres only"
netfault_partition "$CUT" "$PG_IP" || { fail "partition $CUT"; finish; }
CUT_AT=$(date +%s)

# ---- while half-partitioned -----------------------------------------------------

# Every check below runs through the takeover and the steady window after it:
# a healthy instance turning unhealthy, or a DNS member count dropping, fails.
health_flips=0 dns_drops=0 dns_answers=0 samples=0 takeover_at=
end=$((CUT_AT + TAKEOVER_BOUND + STEADY_SECONDS))
while [ "$(date +%s)" -lt "$end" ]; do
  samples=$((samples + 1))
  now_healthy=$(healthy_instances "$CUT") || now_healthy=$HEALTHY_BEFORE
  missing=$(comm -23 <(sort <<<"$HEALTHY_BEFORE") <(sort <<<"$now_healthy"))
  if [ -n "$missing" ]; then
    health_flips=$((health_flips + 1))
    log "no longer healthy: $(tr '\n' ' ' <<<"$missing")"
  fi
  for type in "${DNS_TYPES[@]}"; do
    count=$(dns_members "$SURVIVOR" "$type")
    [ -n "$count" ] || continue
    dns_answers=$((dns_answers + 1))
    [ "$count" -ge "${DNS_BEFORE[$type]}" ] || { dns_drops=$((dns_drops + 1)); log "$type DNS members $count < ${DNS_BEFORE[$type]}"; }
  done
  if [ -z "$takeover_at" ]; then
    read -r holder heartbeat <<<"$(poller_record)"
    [ "$holder" = "$SURVIVOR_ID" ] && [ "${heartbeat:-0}" -gt "$CUT_AT" ] && takeover_at=$(date +%s)
  fi
  sleep 3
done
check "over $samples readings while $CUT was half-partitioned, no other instance turned unhealthy in Quartermaster ($health_flips readings saw one)" [ "$health_flips" = 0 ]
check "Quartermaster answered Navigator's DNS membership query $dns_answers times while $CUT was cut off" [ "$dns_answers" -ge 1 ]
check "the healthy DNS members of ${DNS_TYPES[*]} never dropped while $CUT was cut off ($dns_drops answers dropped)" [ "$dns_drops" = 0 ]
took_over_in_time() { [ -n "$takeover_at" ] && [ $((takeover_at - CUT_AT)) -le "$TAKEOVER_BOUND" ]; }
check "$SURVIVOR took the health poller election within ${TAKEOVER_BOUND}s of the cut" took_over_in_time

# ---- lifted ---------------------------------------------------------------------

log "lift the partition"
netfault_stop "$CUT"
PARTITIONED=0
suppressed_rose() {
  local metrics
  metrics=$(metrics_of "$CUT") || return 1
  [ "$(counter_value quartermaster_health_poller_suppressed_rounds_total <<<"$metrics")" -gt "${SUPPRESSED_BEFORE:-0}" ]
}
eventually "$RECOVER_BOUND" "$CUT counted the rounds it suppressed while cut off (quartermaster_health_poller_suppressed_rounds_total above $SUPPRESSED_BEFORE)" suppressed_rose
eventually "$RECOVER_BOUND" "$CUT is healthy again" stack_healthy "$CUT"
finish
