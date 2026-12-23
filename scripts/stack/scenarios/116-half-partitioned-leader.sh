#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, cuts one replica off from its peers; on staging that host carries several services at once
# concurrency: exclusive
# services: decklog periscope
# A half-partitioned host reaches its stores but nothing else: one Periscope
# ingest replica keeps Postgres, Kafka and ClickHouse while its peers and
# monitoring (here the stack-runner) cannot reach it (lib.sh
# netfault_partition). Postgres keeps its sessions, so it keeps winning ledger
# leases and rebuilding ledgers correctly, as regional-eu-1 did behind a
# partial Hetzner null route. Within bounded times:
#   - the cut replica's metrics cannot be scraped, and Postgres keeps its
#     sessions: it is half-partitioned, not gone;
#   - the surviving replica exports, from the shared elected-job store, the cut
#     replica as the holder of a ledger it was the recorded holder of before
#     the cut, with progress recorded after the cut, while monitoring cannot
#     scrape it: the series the alert rules join (pkg/grafana/rules/
#     frameworks.yml) then say ElectedJobLeaderUnobservable and not
#     ElectedJobNoProgress;
#   - with the partition lifted the replica can be scraped again and
#     identifies as the holder it records.
# Both replicas take each ledger's chunk lock in turn, once per 5-minute pass,
# and a ledger's record names the replica that last rebuilt a chunk of it: a
# pass that finds the ledger caught up leaves the record alone. The replica
# whose pass first follows each new 5-minute window rebuilds it, so it stays
# the ledger's recorded holder pass after pass. The scenario cuts whichever
# replica the other exports as a ledger's holder and watches that ledger's
# record for the cut replica's next chunk, one pass later.
# Catches: an elected job observable only through its leader's own scrape, so
# a half-partitioned leader is indistinguishable from a stalled job.
. "$(dirname "$0")/../lib.sh"

need jq curl psql docker || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'partitioning hosts needs an isolated stack'; finish; }

SESSION_BOUND=${STACK_PARTITION_SESSION_SECONDS:-60}
EXPORT_BOUND=${STACK_PARTITION_EXPORT_SECONDS:-360}
# Each replica runs a pass of every ledger every 5 minutes, so one of them is a
# ledger's recorded holder, and the holder checkpoints its next chunk, within
# two passes.
LEDGER_BOUND=${STACK_PARTITION_LEDGER_SECONDS:-720}
RECOVER_BOUND=${STACK_PARTITION_RECOVER_SECONDS:-180}
REPLICAS=(periscope-ingest periscope-ingest-2)

for svc in "${REPLICAS[@]}"; do
  stack_service_exists "$svc" || { blocked "$svc is not running; the stack lacks a second Periscope ingest replica"; finish; }
done

# replica_id <service>: the identity the replica records and exports, its host name.
replica_id() { docker inspect -f '{{.Config.Hostname}}' "$(container_of "$1")" 2>/dev/null; }
metrics_of() { curl -fsS -m 5 "http://$1:18005/metrics" 2>/dev/null; }
# ledgers_held_by <holder>: the ledger jobs the metrics on stdin name holder
# as the latest holder of.
ledgers_held_by() {
  awk -v h="$1" 'index($1, "frameworks_elected_job_holder_info{") == 1 && index($1, "holder=\"" h "\"") &&
    match($1, /elected_job="ledger:[^"]*"/) { print substr($1, RSTART + 13, RLENGTH - 14) }'
}
# exported_holder <job>: the holder of the job in the metrics on stdin.
exported_holder() {
  awk -v job="$1" 'index($1, "frameworks_elected_job_holder_info{") == 1 && index($1, "elected_job=\"" job "\"") &&
    match($1, /holder="[^"]*"/) { print substr($1, RSTART + 8, RLENGTH - 9); exit }'
}
# exported_value <metric> <job>: the job's value of the metric on stdin, in whole units.
exported_value() {
  awk -v m="$1" -v job="$2" 'index($1, m "{") == 1 && index($1, "elected_job=\"" job "\"") { printf "%d\n", $2; exit }'
}
# replica_ids: the identities the metrics on stdin export as their own.
replica_ids() {
  awk 'index($1, "frameworks_elected_job_replica_info{") == 1 && match($1, /holder="[^"]*"/) { print substr($1, RSTART + 8, RLENGTH - 9) }'
}
# unobservable_progress_in <metrics> <job> <holder> <cut-at> <now> <scraped-ids>:
# the metrics name holder as the job's holder with a heartbeat after cut-at and
# progress recorded with it, within the job's deadline at now, and holder is
# not among the scraped identities.
unobservable_progress_in() {
  local holder heartbeat progress deadline
  holder=$(exported_holder "$2" <<<"$1")
  heartbeat=$(exported_value frameworks_elected_job_heartbeat_timestamp_seconds "$2" <<<"$1")
  progress=$(exported_value frameworks_elected_job_progress_timestamp_seconds "$2" <<<"$1")
  deadline=$(exported_value frameworks_elected_job_progress_deadline_seconds "$2" <<<"$1")
  [ "$holder" = "$3" ] && [ -n "$deadline" ] || return 1
  [ "${heartbeat:-0}" -gt "$4" ] && [ "${progress:-0}" -ge $((${heartbeat:-0} - 1)) ] || return 1
  ! grep -qxF "$3" <<<"$6" || return 1
  [ $(($5 - progress)) -lt "$deadline" ]
}
# scraped_ids: the identities of every replica the stack-runner can scrape.
scraped_ids() {
  local svc
  for svc in "${REPLICAS[@]}"; do metrics_of "$svc" | replica_ids; done
}

# pick_cut: sets CUT to a replica that the other replica, SURVIVOR, exports as
# the holder of the ledger LEDGER_JOB.
pick_cut() {
  local holder other job
  for holder in "${REPLICAS[@]}"; do
    for other in "${REPLICAS[@]}"; do
      [ "$other" != "$holder" ] || continue
      job=$(metrics_of "$other" | ledgers_held_by "${ID[$holder]}" | head -1)
      [ -n "$job" ] || continue
      CUT=$holder SURVIVOR=$other LEDGER_JOB=$job
      return 0
    done
  done
  return 1
}

declare -A ID
for svc in "${REPLICAS[@]}"; do
  ID[$svc]=$(replica_id "$svc")
  [ -n "${ID[$svc]}" ] || { blocked "no identity for $svc"; finish; }
done
STORES=()
for svc in postgres kafka clickhouse; do
  ip=$(stack_ipv4 "$svc")
  [ -n "$ip" ] || { blocked "no stack address for $svc"; finish; }
  STORES+=("$ip")
done

both_identify() {
  local ids svc
  ids=$(scraped_ids)
  for svc in "${REPLICAS[@]}"; do grep -qxF "${ID[$svc]}" <<<"$ids" || return 1; done
}
eventually "$EXPORT_BOUND" "before the cut, both replicas can be scraped and export their identities" both_identify

CUT= SURVIVOR= LEDGER_JOB=
eventually "$LEDGER_BOUND" "before the cut, one Periscope ingest replica exports the other as the holder of a ledger" pick_cut || finish
CUT_ID=${ID[$CUT]}
CUT_IP=$(stack_ipv4 "$CUT")
[ -n "$CUT_IP" ] || { blocked "no stack address for $CUT"; finish; }
log "$SURVIVOR exports $CUT ($CUT_ID) as the holder of $LEDGER_JOB"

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

# One reading of the survivor's metrics must show the cut replica as the
# ledger's holder, with a heartbeat after the cut and progress recorded with
# it (so the cut replica checkpointed a chunk while partitioned), no scraped
# replica identifying as it (ElectedJobLeaderUnobservable) and that progress
# within the job's deadline (no ElectedJobNoProgress).
cut_leader_unobservable_but_progressing() {
  local metrics
  metrics=$(metrics_of "$SURVIVOR") || return 1
  unobservable_progress_in "$metrics" "$LEDGER_JOB" "$CUT_ID" "$CUT_AT" "$(date +%s)" "$(scraped_ids)"
}
eventually "$LEDGER_BOUND" "$SURVIVOR exports the half-partitioned $CUT as $LEDGER_JOB's holder, progressing after the cut and unobservable" cut_leader_unobservable_but_progressing

# ---- lifted ---------------------------------------------------------------------

log "lift the partition"
netfault_stop "$CUT"
PARTITIONED=0
identifies_again() { grep -qxF "$CUT_ID" <<<"$(scraped_ids)"; }
eventually "$RECOVER_BOUND" "$CUT can be scraped again and identifies as $CUT_ID" identifies_again
survivor_exports_the_job() { [ -n "$(metrics_of "$SURVIVOR" | exported_holder "$LEDGER_JOB")" ]; }
eventually "$RECOVER_BOUND" "$SURVIVOR still exports $LEDGER_JOB's holder" survivor_exports_the_job
finish
