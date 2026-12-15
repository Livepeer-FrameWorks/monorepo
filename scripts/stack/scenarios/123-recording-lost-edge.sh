#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, stops an edge's Helmsman and removes a recording's files on it
# tenant: qa
# concurrency: exclusive
# services: commodore edge foghorn
# A recording whose edge loses it mid-capture: Helmsman is down while its writer
# dies and the recording's files go, so the restarted Helmsman holds no job and
# no layout for it. Each stop Foghorn sends then reaches a node that runs no
# writer for the recording; that answer must settle the recording from the
# segment ledger and clear the stop obligation.
# Catches: staging, the "no writer" answer was refused as a previous source
# writer's report and the stop re-sent every 20 s for hours; a writer on another
# node whose pull of the stream was evaluated as a viewer.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl python3 || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'stops an edge Helmsman and removes its recording files'; finish; }
LOG_SINCE=$(utc_now)
log "an edge that loses a recording mid-capture settles it"
STORE=${STACK_EDGE_STORAGE_DIR:-/data/storage}
LOST_PUB=""
LOST_EDGE=""
HELMSMAN_DOWN=0
trap '[ -n "$LOST_PUB" ] && kill "$LOST_PUB" 2>/dev/null; [ "$HELMSMAN_DOWN" = 1 ] && stack_exec "$LOST_EDGE" /command/s6-svc -u /run/service/helmsman' EXIT
SL=$(create_stream "stack-recording-lost-$(date +%s)" true)
KL=$(echo "$SL" | jq -r '.streamKey // empty')
LOST_UUID=$(echo "$SL" | jq -r '.streamId // empty')
[ -n "$KL" ] && [ -n "$LOST_UUID" ] || { fail "createStream: $SL"; finish; }
LOST_PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KL" 640x360 15 600) || { fail "lost-recording publisher was not admitted"; finish; }
lost_row() { # "hash|status|stop obligation|uploaded segments|recording node" of the stream's newest recording
  pg "$FOGHORN_A_DB" "SELECT a.artifact_hash || '|' || COALESCE(a.status,'') || '|' || COALESCE(a.dvr_start_dispatch->>'state','') || '|' ||
      (SELECT count(*) FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash AND s.status = 'uploaded') || '|' ||
      COALESCE(a.dvr_start_dispatch->>'node_id','')
    FROM foghorn.artifacts a WHERE a.tenant_id='$STACK_TENANT_ID' AND a.artifact_type='dvr' AND a.stream_id='$LOST_UUID'
    ORDER BY a.created_at DESC LIMIT 1"
}
lost_uploading() { LOST=$(lost_row); [[ "$LOST" =~ ^[a-z0-9]+\|recording\|[^|]*\|[1-9][0-9]*\| ]]; }
eventually 120 "the lost recording uploads a segment" lost_uploading || finish
LOST_HASH=${LOST%%|*}
LOST_NODE=${LOST##*|}
for svc in "$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE"; do
  [ "$(stack_exec "$svc" printenv NODE_ID 2>/dev/null)" = "$LOST_NODE" ] && LOST_EDGE=$svc
done
[ -n "$LOST_EDGE" ] || { fail "no edge service runs recording node $LOST_NODE"; finish; }
echo "    recording $LOST_HASH on $LOST_EDGE ($LOST_NODE)"
# A writer on another node pulls the stream with its own source credential, so
# the ingest edge admits that pull as the writer's, not as a viewer.
if [ "$LOST_EDGE" != "$STACK_EDGE_A_SERVICE" ]; then
  LOST_INTERNAL=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(stream_internal_name,'') FROM foghorn.artifacts WHERE artifact_hash='$LOST_HASH'")
  writer_pull_admitted() {
    [ -n "$LOST_INTERNAL" ] && [ -n "$(log_json "$LOG_SINCE" "select(.msg == \"Admitting DTSC connection as accepted origin pull\" and .dest_node == \"$LOST_NODE\" and ((.internal_name // \"\") | contains(\"$LOST_INTERNAL\")))" "${FOGHORN_SERVICES[@]}")" ]
  }
  check "the ingest edge admitted the writer's pull of $LOST_INTERNAL as that pull" writer_pull_admitted
fi
FAULT_AT=$(utc_now)
HELMSMAN_DOWN=1
stack_exec "$LOST_EDGE" /command/s6-svc -wd -T 30000 -d /run/service/helmsman || { fail "stop Helmsman on $LOST_EDGE"; finish; }
kill "$LOST_PUB" 2>/dev/null
LOST_PUB=""
# The writer is the Mist output whose push target names the recording; Mist
# does not restart a push Helmsman started, and Helmsman is down. The shell
# itself names the hash in its own command line, so it skips its own pid.
stack_exec "$LOST_EDGE" sh -c "for p in /proc/[0-9]*; do [ \"\${p#/proc/}\" = \"\$\$\" ] && continue; tr '\\0' ' ' <\"\$p/cmdline\" 2>/dev/null | grep -q '$LOST_HASH' && kill -9 \"\${p#/proc/}\"; done; rm -rf $STORE/dvr/*/$LOST_HASH" ||
  { fail "kill the writer and remove recording $LOST_HASH on $LOST_EDGE"; finish; }
check "no file of recording $LOST_HASH is left on $LOST_EDGE" stack_exec "$LOST_EDGE" sh -c "! ls -d $STORE/dvr/*/$LOST_HASH >/dev/null 2>&1"
stack_exec "$LOST_EDGE" /command/s6-svc -u /run/service/helmsman || { fail "start Helmsman on $LOST_EDGE"; finish; }
HELMSMAN_DOWN=0
# Foghorn's recovery drain re-sends an owed stop once it is two minutes old, on a one-minute scan.
lost_settled() {
  LOST=$(lost_row)
  echo "    recording|status|obligation|uploaded|node: $LOST"
  [[ "$LOST" =~ ^[a-z0-9]+\|(completed|completed_partial|failed)\|\| ]]
}
eventually 360 "the lost recording reaches a terminal state with no stop obligation" lost_settled
SETTLED_AT=$(utc_now)
# A recording that held uploaded segments keeps them: it finalizes from the ledger.
finalized_from_ledger() { [[ "$LOST" =~ \|completed(_partial)?\|\|[1-9] ]]; }
check "the lost recording finalized from its uploaded segments ($LOST)" finalized_from_ledger
fenced_reports() { log_json "$FAULT_AT" "select(.dvr_hash == \"$LOST_HASH\" and .msg == \"FinalizeDVR failed\")" "${FOGHORN_SERVICES[@]}"; }
no_fenced_reports() { [ -z "$(fenced_reports)" ]; }
check "Foghorn refused no stop report of the lost recording ($(fenced_reports | wc -l | tr -d ' ') refused)" no_fenced_reports
# Past one more drain scan no stop of the settled recording reaches the edge.
sleep 70
stops_after_settle() { log_json "$SETTLED_AT" "select(.dvr_hash == \"$LOST_HASH\" and .msg == \"Stopping DVR recording\")" "$LOST_EDGE"; }
no_stops_after_settle() { [ -z "$(stops_after_settle)" ]; }
check "no stop of the settled recording reached $LOST_EDGE ($(stops_after_settle | wc -l | tr -d ' ') stops)" no_stops_after_settle
finish
