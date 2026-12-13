#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, cuts one Periscope ingest replica off from everything but its stores
# A half-partitioned host reaches its stores but nothing else: one Periscope
# ingest replica keeps Postgres, Kafka and ClickHouse while its peers and
# monitoring (here the stack-runner) cannot reach it (lib.sh
# netfault_partition). Postgres keeps its sessions, so it keeps winning ledger
# leases and rebuilding ledgers correctly, as regional-eu-1 did behind a
# partial Hetzner null route. Within bounded times:
#   - the cut replica's metrics cannot be scraped, and Postgres keeps its
#     sessions: it is half-partitioned, not gone;
#   - the surviving replica exports, from the shared elected-job store, the cut
#     replica as the delivery ledger's holder with progress recorded after the
#     cut;
#   - the series the alert rules join (pkg/grafana/rules/frameworks.yml) then
#     say ElectedJobLeaderUnobservable and not ElectedJobNoProgress;
#   - with the partition lifted the replica can be scraped again and
#     identifies as the holder it records, which clears the unobservable
#     condition.
# Catches: an elected job observable only through its leader's own scrape, so
# a half-partitioned leader is indistinguishable from a stalled job.
. "$(dirname "$0")/../lib.sh"

need jq curl psql docker || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'partitioning hosts needs an isolated stack'; finish; }

SESSION_BOUND=${STACK_PARTITION_SESSION_SECONDS:-60}
EXPORT_BOUND=${STACK_PARTITION_EXPORT_SECONDS:-360}
# Each replica runs a ledger pass every 5 minutes, so the cut replica holds the
# lease and checkpoints a chunk within two passes.
LEDGER_BOUND=${STACK_PARTITION_LEDGER_SECONDS:-720}
RECOVER_BOUND=${STACK_PARTITION_RECOVER_SECONDS:-180}
LEDGER_JOB=ledger:delivery_usage_5m
REPLICAS=(periscope-ingest periscope-ingest-2)

for svc in "${REPLICAS[@]}"; do
  stack_service_exists "$svc" || { blocked "$svc is not running; the stack lacks a second Periscope ingest replica"; finish; }
done

# replica_id <service>: the identity the replica records and exports, its host name.
replica_id() { docker inspect -f '{{.Config.Hostname}}' "$(container_of "$1")" 2>/dev/null; }
metrics_of() { curl -fsS -m 5 "http://$1:18005/metrics" 2>/dev/null; }
# exported_holder: the holder of LEDGER_JOB in the metrics on stdin.
exported_holder() {
  awk -v job="$LEDGER_JOB" 'index($1, "frameworks_elected_job_holder_info{") == 1 && index($1, "elected_job=\"" job "\"") &&
    match($1, /holder="[^"]*"/) { print substr($1, RSTART + 8, RLENGTH - 9); exit }'
}
# exported_value <metric>: LEDGER_JOB's value of the metric on stdin, in whole units.
exported_value() {
  awk -v m="$1" -v job="$LEDGER_JOB" 'index($1, m "{") == 1 && index($1, "elected_job=\"" job "\"") { printf "%d\n", $2; exit }'
}
# replica_ids: the identities the metrics on stdin export as their own.
replica_ids() {
  awk 'index($1, "frameworks_elected_job_replica_info{") == 1 && match($1, /holder="[^"]*"/) { print substr($1, RSTART + 8, RLENGTH - 9) }'
}
# scraped_ids: the identities of every replica the stack-runner can scrape.
scraped_ids() {
  local svc
  for svc in "${REPLICAS[@]}"; do metrics_of "$svc" | replica_ids; done
}

# The cut replica is the one the store names as the ledger's latest holder.
CUT=periscope-ingest SURVIVOR=periscope-ingest-2
STORED=$(pg periscope "SELECT holder FROM periscope.elected_jobs WHERE job_name = '$LEDGER_JOB'")
if [ -n "$STORED" ] && [ "$STORED" = "$(replica_id periscope-ingest-2)" ]; then
  CUT=periscope-ingest-2 SURVIVOR=periscope-ingest
fi
CUT_ID=$(replica_id "$CUT")
CUT_IP=$(stack_ipv4 "$CUT")
[ -n "$CUT_ID" ] && [ -n "$CUT_IP" ] || { blocked "no identity or address for $CUT"; finish; }
STORES=()
for svc in postgres kafka clickhouse; do
  ip=$(stack_ipv4 "$svc")
  [ -n "$ip" ] || { blocked "no stack address for $svc"; finish; }
  STORES+=("$ip")
done

survivor_exports_the_job() { [ -n "$(metrics_of "$SURVIVOR" | exported_holder)" ]; }
eventually "$EXPORT_BOUND" "before the cut, $SURVIVOR exports the delivery ledger's holder from the store" survivor_exports_the_job
both_identify() {
  local ids
  ids=$(scraped_ids)
  grep -qxF "$CUT_ID" <<<"$ids" && grep -qxF "$(replica_id "$SURVIVOR")" <<<"$ids"
}
eventually "$EXPORT_BOUND" "before the cut, both replicas can be scraped and export their identities" both_identify

netfault_start "$CUT" || finish
PARTITIONED=1
trap '[ "$PARTITIONED" = 1 ] && netfault_stop "$CUT"' EXIT
log "half-partition $CUT ($CUT_ID): it keeps postgres, kafka and clickhouse"
netfault_partition "$CUT" "${STORES[@]}" || { fail "partition $CUT"; finish; }
CUT_AT=$(date +%s)

# ---- while half-partitioned -----------------------------------------------------

unscrapeable() { ! metrics_of "$CUT" >/dev/null; }
check "monitoring cannot scrape the half-partitioned $CUT" unscrapeable
sleep "$SESSION_BOUND"
keeps_sessions() {
  local count
  count=$(pg periscope "SELECT count(*) FROM pg_stat_activity WHERE host(client_addr) = '$CUT_IP'") || return 1
  [ "${count:-0}" -ge 1 ]
}
check "Postgres keeps the sessions of the half-partitioned $CUT after ${SESSION_BOUND}s" keeps_sessions

# The survivor exports the cut replica as the holder, with a heartbeat after
# the cut and progress recorded together with it, so the cut replica itself
# checkpointed a chunk while partitioned.
cut_leader_progresses() {
  local metrics holder heartbeat progress
  metrics=$(metrics_of "$SURVIVOR") || return 1
  holder=$(exported_holder <<<"$metrics")
  heartbeat=$(exported_value frameworks_elected_job_heartbeat_timestamp_seconds <<<"$metrics")
  progress=$(exported_value frameworks_elected_job_progress_timestamp_seconds <<<"$metrics")
  [ "$holder" = "$CUT_ID" ] && [ "${heartbeat:-0}" -gt "$CUT_AT" ] && [ "${progress:-0}" -ge $((${heartbeat:-0} - 1)) ]
}
eventually "$LEDGER_BOUND" "$SURVIVOR exports the half-partitioned $CUT as the delivery ledger's holder, progressing after the cut" cut_leader_progresses

# The alert rules' joins, evaluated on what monitoring can scrape: the stored
# holder is no scraped replica (ElectedJobLeaderUnobservable) and its progress
# is within the job's deadline (no ElectedJobNoProgress).
unobservable_but_progressing() {
  local metrics holder progress deadline
  metrics=$(metrics_of "$SURVIVOR") || return 1
  holder=$(exported_holder <<<"$metrics")
  progress=$(exported_value frameworks_elected_job_progress_timestamp_seconds <<<"$metrics")
  deadline=$(exported_value frameworks_elected_job_progress_deadline_seconds <<<"$metrics")
  [ "$holder" = "$CUT_ID" ] && [ -n "$deadline" ] || return 1
  ! grep -qxF "$holder" <<<"$(scraped_ids)" || return 1
  [ $(($(date +%s) - ${progress:-0})) -lt "$deadline" ]
}
eventually "$LEDGER_BOUND" "the exported series say the ledger's leader is unobservable but progressing" unobservable_but_progressing

# ---- lifted ---------------------------------------------------------------------

log "lift the partition"
netfault_stop "$CUT"
PARTITIONED=0
identifies_again() { grep -qxF "$CUT_ID" <<<"$(scraped_ids)"; }
eventually "$RECOVER_BOUND" "$CUT can be scraped again and identifies as $CUT_ID" identifies_again
eventually "$RECOVER_BOUND" "$SURVIVOR still exports the delivery ledger's holder" survivor_exports_the_job
finish
